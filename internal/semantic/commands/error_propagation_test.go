package commands

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

type closeErrorStorage struct {
	semantic.Storage
}

func (s closeErrorStorage) Close() error {
	_ = s.Storage.Close()
	return errBoom
}

func (s closeErrorStorage) statsTracker() semantic.MemoryStatsTracker {
	return s.Storage.(semantic.MemoryStatsTracker)
}

func (s closeErrorStorage) TrackMemoryRetrieval(ctx context.Context, memoryID, query string, score float32) error {
	return s.statsTracker().TrackMemoryRetrieval(ctx, memoryID, query, score)
}

func (s closeErrorStorage) TrackMemoryRetrievalBatch(ctx context.Context, retrievals []semantic.MemoryRetrieval, query string) error {
	return s.statsTracker().TrackMemoryRetrievalBatch(ctx, retrievals, query)
}

func (s closeErrorStorage) GetMemoryStats(ctx context.Context, memoryID string) (*semantic.RetrievalStats, error) {
	return s.statsTracker().GetMemoryStats(ctx, memoryID)
}

func (s closeErrorStorage) GetAllMemoryStats(ctx context.Context) ([]semantic.RetrievalStats, error) {
	return s.statsTracker().GetAllMemoryStats(ctx)
}

func (s closeErrorStorage) GetMemoryRetrievalHistory(ctx context.Context, memoryID string, limit int) ([]semantic.RetrievalLogEntry, error) {
	return s.statsTracker().GetMemoryRetrievalHistory(ctx, memoryID, limit)
}

func (s closeErrorStorage) PruneMemoryRetrievalLog(ctx context.Context, olderThanDays int) (int64, error) {
	return s.statsTracker().PruneMemoryRetrievalLog(ctx, olderThanDays)
}

func (s closeErrorStorage) UpdateMemoryStatsStatus(ctx context.Context, memoryID, status string) error {
	return s.statsTracker().UpdateMemoryStatsStatus(ctx, memoryID, status)
}

func withFailingStorageClose(t *testing.T) {
	t.Helper()
	original := createStorage
	createStorage = func(indexPath string, embeddingDim int) (semantic.Storage, error) {
		storage, err := original(indexPath, embeddingDim)
		if err != nil {
			return nil, err
		}
		return closeErrorStorage{Storage: storage}, nil
	}
	t.Cleanup(func() { createStorage = original })
}

type unlockErrorLock struct {
	*semantic.IndexLock
}

func (l unlockErrorLock) Unlock() error {
	_ = l.IndexLock.Unlock()
	return errBoom
}

func withFailingIndexUnlock(t *testing.T) {
	t.Helper()
	original := newIndexLock
	newIndexLock = func(indexPath, backend, collection string) indexLocker {
		return unlockErrorLock{IndexLock: semantic.NewIndexLock(indexPath, backend, collection)}
	}
	t.Cleanup(func() { newIndexLock = original })
}

// TestMutatingCommandsReturnStorageCloseErrors defends the exit status of every
// command that commits changes and then closes its store: a close failure must
// reach the caller instead of turning a completed-looking run into a false success.
func TestMutatingCommandsReturnStorageCloseErrors(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T) func() error
	}{
		{
			name: "index",
			setup: func(t *testing.T) func() error {
				dir := newWorkspace(t)
				useEmbedder(t, newFakeEmbedder(t))
				writeFile(t, filepath.Join(dir, "sample.go"), sampleGoSource)
				return func() error {
					return runIndex(context.Background(), ".", indexOpts{skipCalibration: true, jsonOutput: true})
				}
			},
		},
		{
			name: "index update",
			setup: func(t *testing.T) func() error {
				dir := newWorkspace(t)
				useEmbedder(t, newFakeEmbedder(t))
				writeFile(t, filepath.Join(dir, "sample.go"), sampleGoSource)
				if err := runIndex(context.Background(), ".", indexOpts{skipCalibration: true}); err != nil {
					t.Fatalf("seed index: %v", err)
				}
				writeFile(t, filepath.Join(dir, "sample.go"), sampleGoSource+"\n// Changed.\n")
				return func() error {
					return runIndexUpdate(context.Background(), ".", updateOpts{noGit: true, jsonOutput: true})
				}
			},
		},
		{
			name: "index update git mode",
			setup: func(t *testing.T) func() error {
				dir := newWorkspace(t)
				useEmbedder(t, newFakeEmbedder(t))
				writeFile(t, filepath.Join(dir, "first.go"), sampleGoSource)
				runGit(t, dir, "init")
				runGit(t, dir, "add", "-A")
				runGit(t, dir, "commit", "-m", "first")
				buildIndex(t)
				writeFile(t, filepath.Join(dir, "second.go"), "package sample\n\nfunc SecondCommitSymbol() {}\n")
				runGit(t, dir, "add", "-A")
				runGit(t, dir, "commit", "-m", "second")
				return func() error {
					return runIndexUpdate(context.Background(), ".", updateOpts{since: "HEAD~1", jsonOutput: true})
				}
			},
		},
		{
			name: "collection delete",
			setup: func(t *testing.T) func() error {
				newWorkspace(t)
				useEmbedder(t, newFakeEmbedder(t))
				seedMemories(t, newMemory("mem-delete-domain", "q", "a"))
				return func() error {
					return runCollectionDelete(context.Background(), collectionDeleteOpts{domain: "memory", force: true, jsonOutput: true})
				}
			},
		},
		{
			name: "memory store",
			setup: func(t *testing.T) func() error {
				newWorkspace(t)
				useEmbedder(t, newFakeEmbedder(t))
				return func() error {
					return runMemoryStore(context.Background(), memoryStoreOpts{question: "q", answer: "a", jsonOutput: true})
				}
			},
		},
		{
			name: "memory promote",
			setup: func(t *testing.T) func() error {
				dir := newWorkspace(t)
				useEmbedder(t, newFakeEmbedder(t))
				seedMemories(t, newMemory("mem-promote-close", "q", "a"))
				target := writeFile(t, filepath.Join(dir, "CLAUDE.md"), "# Project\n")
				return func() error {
					return runMemoryPromote(context.Background(), memoryPromoteOpts{id: "mem-promote-close", target: target, section: "Learned", jsonOutput: true})
				}
			},
		},
		{
			name: "memory import",
			setup: func(t *testing.T) func() error {
				dir := newWorkspace(t)
				useEmbedder(t, newFakeEmbedder(t))
				source := writeFile(t, filepath.Join(dir, "memory.yaml"), "entries:\n  - id: mem-import-close\n    canonical_question: q\n    current_answer: a\n")
				return func() error {
					return runMemoryImport(context.Background(), memoryImportOpts{source: source, jsonOutput: true})
				}
			},
		},
		{
			name: "memory delete",
			setup: func(t *testing.T) func() error {
				newWorkspace(t)
				useEmbedder(t, newFakeEmbedder(t))
				seedMemories(t, newMemory("mem-delete-close", "q", "a"))
				return func() error {
					return runMemoryDelete(context.Background(), memoryDeleteOpts{id: "mem-delete-close", jsonOutput: true})
				}
			},
		},
		{
			name: "memory search with telemetry",
			setup: func(t *testing.T) func() error {
				newWorkspace(t)
				useEmbedder(t, newFakeEmbedder(t))
				seedMemories(t, newMemory("mem-search-close", "q", "a"))
				return func() error {
					return runMemorySearch(context.Background(), memorySearchOpts{query: "q", topK: 1, jsonOutput: true})
				}
			},
		},
		{
			name: "memory stats prune",
			setup: func(t *testing.T) func() error {
				newWorkspace(t)
				useEmbedder(t, newFakeEmbedder(t))
				seedMemories(t, newMemory("mem-prune-close", "q", "a"))
				return func() error {
					return runMemoryStats(context.Background(), memoryStatsOpts{pruneMode: true, olderThan: 30, skipConfirm: true, jsonOutput: true})
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := tt.setup(t)
			withFailingStorageClose(t)
			var err error
			out := captureStdout(t, func() { err = run() })
			if !errors.Is(err, errBoom) {
				t.Errorf("operation returned %v after storage close failed with %v", err, errBoom)
			}
			if out != "" {
				t.Errorf("operation emitted a success document before close failed:\n%s", out)
			}
		})
	}
}

// TestRunIndexReportsIncompleteAndCloseFailure defends the compound failure:
// when files were skipped and Close also fails, one structured report and the
// returned error must retain both causes instead of dropping the cleanup error.
func TestRunIndexReportsIncompleteAndCloseFailure(t *testing.T) {
	dir := newWorkspace(t)
	useEmbedder(t, newBrokenEmbedder(t))
	writeFile(t, filepath.Join(dir, "sample.go"), sampleGoSource)
	withFailingStorageClose(t)

	var err error
	out := captureStdout(t, func() {
		err = runIndex(context.Background(), ".", indexOpts{skipCalibration: true, jsonOutput: true})
	})
	if !errors.Is(err, errBoom) {
		t.Errorf("index returned %v, want the close failure %v", err, errBoom)
	}
	if !strings.Contains(err.Error(), "no file was indexed") || !strings.Contains(err.Error(), "failed to close storage") {
		t.Errorf("index error = %q, want both incomplete indexing and close failure", err)
	}
	var payload map[string]any
	decodeJSON(t, out, &payload)
	message, _ := payload["message"].(string)
	if payload["error"] != true || !strings.Contains(message, "no file was indexed") || !strings.Contains(message, "failed to close storage") {
		t.Errorf("structured error does not report both failures:\n%s", out)
	}
}

// TestIndexCommandsReturnUnlockErrors defends both index lock release paths:
// releasing the cross-process guard is part of the operation, so its failure
// cannot be discarded while the command reports success.
func TestIndexCommandsReturnUnlockErrors(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T) func() error
	}{
		{
			name: "index",
			setup: func(t *testing.T) func() error {
				dir := newWorkspace(t)
				useEmbedder(t, newFakeEmbedder(t))
				writeFile(t, filepath.Join(dir, "sample.go"), sampleGoSource)
				return func() error {
					return runIndex(context.Background(), ".", indexOpts{skipCalibration: true, jsonOutput: true})
				}
			},
		},
		{
			name: "index update",
			setup: func(t *testing.T) func() error {
				dir := newWorkspace(t)
				useEmbedder(t, newFakeEmbedder(t))
				writeFile(t, filepath.Join(dir, "sample.go"), sampleGoSource)
				if err := runIndex(context.Background(), ".", indexOpts{skipCalibration: true}); err != nil {
					t.Fatalf("seed index: %v", err)
				}
				return func() error {
					return runIndexUpdate(context.Background(), ".", updateOpts{noGit: true, jsonOutput: true})
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := tt.setup(t)
			withFailingIndexUnlock(t)
			var err error
			out := captureStdout(t, func() { err = run() })
			if !errors.Is(err, errBoom) {
				t.Errorf("operation returned %v after index unlock failed with %v", err, errBoom)
			}
			if out != "" {
				t.Errorf("operation emitted a success document before unlock failed:\n%s", out)
			}
		})
	}
}

type failOnceWriter struct {
	writes int
}

func (w *failOnceWriter) Write(p []byte) (int, error) {
	if w.writes == 0 {
		w.writes = -1
		return 0, errBoom
	}
	if w.writes > 0 {
		w.writes--
	}
	return len(p), nil
}

// TestRefOutputReturnsWriteErrors defends every checked write in callers and
// refs, including the deferred name-match and staleness blocks. Each case allows
// the earlier writes to succeed so only the named write can supply the error.
func TestRefOutputReturnsWriteErrors(t *testing.T) {
	edge := sampleEdges()[0]
	stale := &semantic.Staleness{State: semantic.StalenessUnknown, Reason: semantic.StalenessReasonNotGit}
	zero := &zeroEdges{Status: zeroNoneRecorded, Message: "none recorded"}
	tests := []struct {
		name          string
		successWrites int
		run           func(io.Writer) error
	}{
		{"callers zero diagnosis", 0, func(w io.Writer) error {
			return formatCallers(w, io.Discard, "Process", nil, nil, zero, nil, false, false, false)
		}},
		{"callers zero without diagnosis", 0, func(w io.Writer) error {
			return formatCallers(w, io.Discard, "Process", nil, nil, nil, nil, false, false, false)
		}},
		{"callers header", 0, func(w io.Writer) error {
			return formatCallers(w, io.Discard, "Process", []semantic.RefEdge{edge}, nil, nil, nil, false, false, false)
		}},
		{"callers row", 1, func(w io.Writer) error {
			return formatCallers(w, io.Discard, "Process", []semantic.RefEdge{edge}, nil, nil, nil, false, false, false)
		}},
		{"callers name-match header", 2, func(w io.Writer) error {
			return formatCallers(w, io.Discard, "Process", []semantic.RefEdge{edge}, []semantic.RefEdge{edge}, nil, nil, false, false, false)
		}},
		{"callers name-match row", 3, func(w io.Writer) error {
			return formatCallers(w, io.Discard, "Process", []semantic.RefEdge{edge}, []semantic.RefEdge{edge}, nil, nil, false, false, false)
		}},
		{"callers staleness", 2, func(w io.Writer) error {
			return formatCallers(w, io.Discard, "Process", []semantic.RefEdge{edge}, nil, nil, stale, false, false, false)
		}},
		{"refs zero diagnosis", 0, func(w io.Writer) error {
			return formatRefs(w, io.Discard, "Process", nil, zero, nil, false, false, false)
		}},
		{"refs zero without diagnosis", 0, func(w io.Writer) error {
			return formatRefs(w, io.Discard, "Process", nil, nil, nil, false, false, false)
		}},
		{"refs header", 0, func(w io.Writer) error {
			return formatRefs(w, io.Discard, "Process", []semantic.RefEdge{edge}, nil, nil, false, false, false)
		}},
		{"refs resolved row", 1, func(w io.Writer) error {
			return formatRefs(w, io.Discard, "Process", []semantic.RefEdge{edge}, nil, nil, false, false, false)
		}},
		{"refs external row", 1, func(w io.Writer) error {
			external := edge
			external.RefTargetID = ""
			return formatRefs(w, io.Discard, "Process", []semantic.RefEdge{external}, nil, nil, false, false, false)
		}},
		{"refs staleness", 2, func(w io.Writer) error {
			return formatRefs(w, io.Discard, "Process", []semantic.RefEdge{edge}, nil, stale, false, false, false)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ResetGlobalsForTesting()
			t.Cleanup(ResetGlobalsForTesting)
			w := &failOnceWriter{writes: tt.successWrites}
			if err := tt.run(w); !errors.Is(err, errBoom) {
				t.Errorf("output returned %v after write failed with %v", err, errBoom)
			}
		})
	}
}

// TestStructuredRefOutputReturnsStalenessWriteErrors defends the stderr warning
// beside --json callers and refs: the JSON can be writable while the diagnostic
// writer has failed, and that failure must still reach the caller.
func TestStructuredRefOutputReturnsStalenessWriteErrors(t *testing.T) {
	stale := &semantic.Staleness{State: semantic.StalenessUnknown, Reason: semantic.StalenessReasonNotGit}
	tests := []struct {
		name string
		run  func(io.Writer, io.Writer) error
	}{
		{"callers", func(w, errW io.Writer) error {
			return formatCallers(w, errW, "Process", nil, nil, nil, stale, true, false, false)
		}},
		{"refs", func(w, errW io.Writer) error {
			return formatRefs(w, errW, "Process", nil, nil, stale, true, false, false)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ResetGlobalsForTesting()
			t.Cleanup(ResetGlobalsForTesting)
			var out bytes.Buffer
			if err := tt.run(&out, &failOnceWriter{}); !errors.Is(err, errBoom) {
				t.Errorf("output returned %v after staleness write failed with %v", err, errBoom)
			}
		})
	}
}

// TestSetupReturnsOutputWriteErrors defends setup's action report: a failed
// report write must not be returned as a successful setup.
func TestSetupReturnsOutputWriteErrors(t *testing.T) {
	ResetGlobalsForTesting()
	t.Cleanup(ResetGlobalsForTesting)
	err := runSetup(&failOnceWriter{}, t.TempDir(), setupOptions{dryRun: true, targets: []string{"opencode"}})
	if !errors.Is(err, errBoom) {
		t.Errorf("setup returned %v after its report write failed with %v", err, errBoom)
	}
}

// TestSearchCommandsReturnStalenessWriteErrors defends all four search output
// paths: plain and structured search and multisearch must return a failed
// staleness write instead of silently dropping the diagnostic.
func TestSearchCommandsReturnStalenessWriteErrors(t *testing.T) {
	tests := []struct {
		name string
		run  func() error
	}{
		{"search plain", func() error {
			indexedWorkspace(t)
			return runSearch(context.Background(), "Authenticate", searchOpts{})
		}},
		{"search json", func() error {
			indexedWorkspace(t)
			return runSearch(context.Background(), "Authenticate", searchOpts{jsonOutput: true})
		}},
		{"multisearch plain", func() error {
			indexedWorkspace(t)
			return runMultisearch(context.Background(), []string{"Authenticate"}, multisearchOpts{})
		}},
		{"multisearch json", func() error {
			indexedWorkspace(t)
			return runMultisearch(context.Background(), []string{"Authenticate"}, multisearchOpts{jsonOutput: true})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := stalenessOutput
			stalenessOutput = func(bool) io.Writer { return &failOnceWriter{} }
			t.Cleanup(func() { stalenessOutput = original })
			var err error
			captureStdout(t, func() { err = tt.run() })
			if !errors.Is(err, errBoom) {
				t.Errorf("command returned %v after its staleness write failed with %v", err, errBoom)
			}
		})
	}
}
