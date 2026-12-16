package semantic

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/qdrant/go-client/qdrant"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// chunkingBackend is one real storage backend: sqlite on disk, or Qdrant behind the
// in-process fake. forget deletes the last-index record the way an index built
// before it existed has none; breakRead makes the record unreadable.
type chunkingBackend struct {
	storage   Storage
	fq        *fakeQdrant // nil for sqlite
	forget    func(t *testing.T)
	breakRead func(t *testing.T)
}

func chunkingBackends() map[string]func(t *testing.T) chunkingBackend {
	return map[string]func(t *testing.T) chunkingBackend{
		"sqlite": func(t *testing.T) chunkingBackend {
			s := newFileStorage(t)
			return chunkingBackend{
				storage: s,
				forget: func(t *testing.T) {
					if _, err := s.db.Exec(`DELETE FROM index_metadata WHERE key = ?`, lastIndexKey); err != nil {
						t.Fatal(err)
					}
				},
				breakRead: func(t *testing.T) {
					if _, err := s.db.Exec(`INSERT OR REPLACE INTO index_metadata (key, value) VALUES (?, '{not json')`, lastIndexKey); err != nil {
						t.Fatal(err)
					}
				},
			}
		},
		"qdrant": func(t *testing.T) chunkingBackend {
			s, fq := newFakeQdrantStorage(t, "chunking_version", 4)
			return chunkingBackend{
				storage: s,
				fq:      fq,
				forget: func(t *testing.T) {
					if _, err := s.client.Delete(context.Background(), &qdrant.DeletePoints{
						CollectionName: "chunking_version",
						Points:         qdrant.NewPointsSelector(qdrant.NewID(lastIndexID())),
					}); err != nil {
						t.Fatal(err)
					}
				},
				breakRead: func(t *testing.T) {
					fq.setFailure("GetPoints", status.Error(codes.Unavailable, "no node"))
				},
			}
		},
	}
}

// indexState renders every chunk, file hash and the last-index record, so a test
// can assert that a rejected run changed none of them.
func indexState(t *testing.T, s Storage) string {
	t.Helper()
	ctx := context.Background()
	chunks, err := s.List(ctx, ListOptions{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	var lines []string
	for _, c := range chunks {
		lines = append(lines, fmt.Sprintf("chunk %s %s %s:%d-%d %q", c.ID, c.FilePath, c.Name, c.StartLine, c.EndLine, c.Content))
	}
	files, err := s.ListIndexedFiles(ctx)
	if err != nil {
		t.Fatalf("ListIndexedFiles() error = %v", err)
	}
	for f := range files {
		h, err := s.GetFileHash(ctx, f)
		if err != nil {
			t.Fatalf("GetFileHash(%s) error = %v", f, err)
		}
		lines = append(lines, fmt.Sprintf("hash %s %s", f, h))
	}
	sort.Strings(lines)
	last, err := s.GetLastIndex(ctx)
	if err != nil {
		t.Fatalf("GetLastIndex() error = %v", err)
	}
	if last != nil {
		lines = append(lines, fmt.Sprintf("last %+v", *last))
	}
	return strings.Join(lines, "\n")
}

func managerAt(storage Storage, version int) *IndexManager {
	m := NewIndexManager(storage, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())
	m.chunkingVersion = version
	return m
}

// TestGotreesitterVersionMatchesGoMod defends the recorded parser version against
// drifting from the parser actually built in: T6's upgrade must change both.
func TestGotreesitterVersionMatchesGoMod(t *testing.T) {
	mod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	want := "github.com/odvcencio/gotreesitter " + GotreesitterVersion + "\n"
	if !strings.Contains(string(mod), want) {
		t.Errorf("go.mod does not require %q; GotreesitterVersion = %q is out of date", strings.TrimSpace(want), GotreesitterVersion)
	}
	// v0.58.0 changes chunk ranges, types and IDs for unchanged source (Epic 49 T2
	// ledger), so the upgrade to it raises the chunking version from 1 to 2.
	// Including StartCol in IDs raises it again to 3 (Epic 50 T1), and
	// disambiguating duplicate Go and HTML chunk IDs raises it to 4 (Epic 55 T1).
	// Windowing the lines outside every named chunk on a clean parse adds chunks
	// for unchanged source, which raises it to 5 (Epic 57 T2). Giving a text
	// window the chunker's language instead of the file extension changes the
	// stored language of unchanged source, which raises it to 6 (EST-11754).
	// Chunking Go's top-level const and var declarations and windowing its
	// package clause, imports and stray comments adds chunks for unchanged Go
	// source, which raises it to 7 (Epic 59 T2). Dropping the PHP text window
	// that holds only the <?php open tag removes a chunk for unchanged PHP
	// source, which raises it to 8 (Epic 60 T1). Recording receiver calls
	// (obj.f()) as calls_by_name adds refs for unchanged JavaScript,
	// TypeScript, Python and Rust source, which raises it to 9 (Epic 28.2 T2).
	// Storing a stable symbol ID on every chunk raises it to 10 (Epic 30 T1).
	if GotreesitterVersion != "v0.58.0" || CurrentChunkingVersion != 10 {
		t.Errorf("GotreesitterVersion = %q, CurrentChunkingVersion = %d; want v0.58.0 at chunking version 10", GotreesitterVersion, CurrentChunkingVersion)
	}
}

// TestIndexManager_ShippedBinaryRefusesAPreUpgradeIndex defends the upgrade's runtime
// notice: an index this binary did not chunk (one recorded at version 1 with
// gotreesitter v0.13.4, a legacy one recording no version, or one recorded at
// version 4, before clean-parse windows, or version 5, whose windows say the file
// extension rather than the chunker's language) is never updated in place by the
// binary as built. Every incremental run fails before writing and names llm-semantic
// index --force, which rebuilds it at the current version. Without the version 5 bump,
// an index-update over a version 4 index would skip every unchanged file and never add
// the windows Epic 57 T2 chunks for lines outside every named chunk; without the
// version 6 bump, a version 5 index would keep its `kt` windows, which `search --lang
// kotlin` misses; without the version 7 bump, a version 6 index would never gain the
// Go const, var and window chunks Epic 59 T2 adds for unchanged Go files; without the
// version 8 bump, a version 7 index would keep the open-tag-only PHP windows Epic 60 T1
// stops producing for unchanged PHP files; without the version 9 bump, a version 8
// index would never gain the calls_by_name refs Epic 28.2 T2 records for unchanged
// files, so callers would answer an empty name-match list that reads as "none";
// without the version 10 bump, a version 9 index would keep returning empty sym values
// for every unchanged file instead of the stable symbol IDs Epic 30 T1 stores.
func TestIndexManager_ShippedBinaryRefusesAPreUpgradeIndex(t *testing.T) {
	olds := []struct {
		name   string
		legacy bool
		record LastIndex
		want   string
	}{
		{"v1", false, LastIndex{ChunkingVersion: 1, ParserVersion: "v0.13.4"}, "chunking version 1 (gotreesitter v0.13.4)"},
		{"legacy", true, LastIndex{}, "chunking version 1 (legacy: the index records no chunking version)"},
		{"v4", false, LastIndex{ChunkingVersion: 4, ParserVersion: "v0.58.0"}, "chunking version 4 (gotreesitter v0.58.0)"},
		{"v5", false, LastIndex{ChunkingVersion: 5, ParserVersion: "v0.58.0"}, "chunking version 5 (gotreesitter v0.58.0)"},
		{"v6", false, LastIndex{ChunkingVersion: 6, ParserVersion: "v0.58.0"}, "chunking version 6 (gotreesitter v0.58.0)"},
		{"v7", false, LastIndex{ChunkingVersion: 7, ParserVersion: "v0.58.0"}, "chunking version 7 (gotreesitter v0.58.0)"},
		{"v8", false, LastIndex{ChunkingVersion: 8, ParserVersion: "v0.58.0"}, "chunking version 8 (gotreesitter v0.58.0)"},
		{"v9", false, LastIndex{ChunkingVersion: 9, ParserVersion: "v0.58.0"}, "chunking version 9 (gotreesitter v0.58.0)"},
	}
	for name, newBackend := range chunkingBackends() {
		for _, old := range olds {
			t.Run(name+"/"+old.name, func(t *testing.T) {
				repo := t.TempDir()
				gitRun(t, repo, "init")
				commitGoFile(t, repo, "one.go", "One")
				b := newBackend(t)
				ctx := context.Background()

				recorded := old.record.ChunkingVersion
				if recorded == 0 {
					recorded = 1
				}
				if _, err := managerAt(b.storage, recorded).Index(ctx, repo, IndexOptions{}); err != nil {
					t.Fatalf("Index() at version %d error = %v", recorded, err)
				}
				if old.legacy {
					b.forget(t)
				} else {
					rec := old.record
					rec.IndexedAt = time.Now()
					mustSetLast(t, b.storage, rec)
				}
				commitGoFile(t, repo, "two.go", "Two")
				before := indexState(t, b.storage)

				shipped := NewIndexManager(b.storage, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())
				for _, run := range []func() error{
					func() error { _, err := shipped.Index(ctx, repo, IndexOptions{}); return err },
					func() error { _, err := shipped.Update(ctx, repo, UpdateOptions{Domain: "code"}); return err },
				} {
					err := run()
					if !errors.Is(err, ErrChunkingVersionMismatch) {
						t.Fatalf("shipped binary on a version %d index: error = %v, want ErrChunkingVersionMismatch", recorded, err)
					}
					for _, want := range []string{old.want, "version 10 (gotreesitter v0.58.0)", "llm-semantic index --force"} {
						if !strings.Contains(err.Error(), want) {
							t.Errorf("error %q does not name %q", err, want)
						}
					}
				}
				if after := indexState(t, b.storage); after != before {
					t.Errorf("rejected runs wrote:\nbefore:\n%s\nafter:\n%s", before, after)
				}

				if _, err := shipped.Index(ctx, repo, IndexOptions{Force: true}); err != nil {
					t.Fatalf("Index(--force) error = %v", err)
				}
				if got := mustLastIndex(t, b.storage); got.ChunkingVersion != 10 || got.ParserVersion != "v0.58.0" {
					t.Errorf("after --force: record = %+v, want chunking version 10 and parser v0.58.0", *got)
				}
			})
		}
	}
}

// TestCheckStaleness_ShippedBinaryReportsAVersion7IndexStale defends the version 8
// bump on the search side: a version 7 index holds the open-tag-only PHP windows Epic
// 60 T1 no longer produces, so the binary as built reports it stale with reason
// chunker_changed even at the indexed commit with a clean tree, where git alone would
// call it fresh. Without the bump the index would read as fresh and the changed PHP
// chunk set would surface only in a changelog note.
func TestCheckStaleness_ShippedBinaryReportsAVersion7IndexStale(t *testing.T) {
	chunk := Chunk{ID: "c1", FilePath: "/a.php", Name: "a.php", Type: ChunkFile, Language: "php", Content: "<?php"}
	for name, newBackend := range chunkingBackends() {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			repo := t.TempDir()
			gitRun(t, repo, "init")
			commitGoFile(t, repo, "one.go", "One")
			b := newBackend(t)
			mustCreate(t, b.storage, chunk)
			mustSetLast(t, b.storage, LastIndex{Commit: gitHead(t, repo), IndexedAt: recordedIndexTime, Root: repo, ChunkingVersion: 7, ParserVersion: "v0.58.0"})

			s := CheckStaleness(ctx, b.storage, repo)
			if s.State != StalenessStale || s.Reason != StalenessReasonChunkerChanged {
				t.Fatalf("State = %q, Reason = %q; want stale, %q", s.State, s.Reason, StalenessReasonChunkerChanged)
			}
			if s.IndexedChunkingVersion != 7 || s.CurrentChunkingVersion != CurrentChunkingVersion || s.LegacyChunking {
				t.Errorf("versions = indexed %d, current %d, legacy %v; want 7, %d, false", s.IndexedChunkingVersion, s.CurrentChunkingVersion, s.LegacyChunking, CurrentChunkingVersion)
			}
		})
	}
}

// TestCheckStaleness_ShippedBinaryReportsAVersion8IndexStale defends the version 9
// bump on the search side: a version 8 index holds no calls_by_name refs, which Epic
// 28.2 T2 records for receiver calls, so the binary as built reports it stale with
// reason chunker_changed even at the indexed commit with a clean tree. Without the
// bump the index would read as fresh while callers answered an empty name-match list
// that reads as "none", not "not indexed".
func TestCheckStaleness_ShippedBinaryReportsAVersion8IndexStale(t *testing.T) {
	chunk := Chunk{ID: "c1", FilePath: "/a.py", Name: "a", Type: ChunkFunction, Language: "py", Content: "def a():\n    obj.f()"}
	for name, newBackend := range chunkingBackends() {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			repo := t.TempDir()
			gitRun(t, repo, "init")
			commitGoFile(t, repo, "one.go", "One")
			b := newBackend(t)
			mustCreate(t, b.storage, chunk)
			mustSetLast(t, b.storage, LastIndex{Commit: gitHead(t, repo), IndexedAt: recordedIndexTime, Root: repo, ChunkingVersion: 8, ParserVersion: "v0.58.0"})

			s := CheckStaleness(ctx, b.storage, repo)
			if s.State != StalenessStale || s.Reason != StalenessReasonChunkerChanged {
				t.Fatalf("State = %q, Reason = %q; want stale, %q", s.State, s.Reason, StalenessReasonChunkerChanged)
			}
			if s.IndexedChunkingVersion != 8 || s.CurrentChunkingVersion != 10 || s.LegacyChunking {
				t.Errorf("versions = indexed %d, current %d, legacy %v; want 8, 10, false", s.IndexedChunkingVersion, s.CurrentChunkingVersion, s.LegacyChunking)
			}
		})
	}
}

// TestCheckStaleness_ShippedBinaryReportsAVersion9IndexStale defends the version 10
// bump on the search side: a version 9 index has no stored symbol IDs, so it must
// report chunker_changed rather than looking current while every sym reads empty.
func TestCheckStaleness_ShippedBinaryReportsAVersion9IndexStale(t *testing.T) {
	chunk := Chunk{ID: "c1", FilePath: "/a.go", Name: "a", Type: ChunkFunction, Language: "go", Content: "func a() {}"}
	for name, newBackend := range chunkingBackends() {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			repo := t.TempDir()
			gitRun(t, repo, "init")
			commitGoFile(t, repo, "one.go", "One")
			b := newBackend(t)
			mustCreate(t, b.storage, chunk)
			mustSetLast(t, b.storage, LastIndex{Commit: gitHead(t, repo), IndexedAt: recordedIndexTime, Root: repo, ChunkingVersion: 9, ParserVersion: "v0.58.0"})

			s := CheckStaleness(ctx, b.storage, repo)
			if s.State != StalenessStale || s.Reason != StalenessReasonChunkerChanged {
				t.Fatalf("State = %q, Reason = %q; want stale, %q", s.State, s.Reason, StalenessReasonChunkerChanged)
			}
			if s.IndexedChunkingVersion != 9 || s.CurrentChunkingVersion != 10 || s.LegacyChunking {
				t.Errorf("versions = indexed %d, current %d, legacy %v; want 9, 10, false", s.IndexedChunkingVersion, s.CurrentChunkingVersion, s.LegacyChunking)
			}
		})
	}
}

// TestLastIndex_ChunkingVersionRoundTrip defends the stored fields on both backends:
// the chunking and parser versions written are the ones read, and a record written
// before they existed reads as version 0 (legacy), not as the current version.
func TestLastIndex_ChunkingVersionRoundTrip(t *testing.T) {
	for name, newBackend := range chunkingBackends() {
		t.Run(name, func(t *testing.T) {
			b := newBackend(t)
			ctx := context.Background()
			want := LastIndex{Commit: "aaaa", IndexedAt: recordedIndexTime, Root: "/r", ChunkingVersion: 7, ParserVersion: "v9.9.9"}
			if err := b.storage.SetLastIndex(ctx, want); err != nil {
				t.Fatalf("SetLastIndex() error = %v", err)
			}
			got := mustLastIndex(t, b.storage)
			if got.ChunkingVersion != 7 || got.ParserVersion != "v9.9.9" {
				t.Errorf("GetLastIndex() = %+v, want chunking version 7 and parser v9.9.9", *got)
			}

			if err := b.storage.SetLastIndex(ctx, LastIndex{Commit: "bbbb", IndexedAt: recordedIndexTime}); err != nil {
				t.Fatalf("SetLastIndex() error = %v", err)
			}
			got = mustLastIndex(t, b.storage)
			if got.ChunkingVersion != 0 || got.ParserVersion != "" {
				t.Errorf("GetLastIndex() of a record with no versions = %+v, want version 0 and no parser", *got)
			}
		})
	}
}

// TestQdrantStorage_LastIndexRejectsCorruptChunkingVersion defends against a mangled
// chunking_version being read as 0, which would pass as legacy version 1.
func TestQdrantStorage_LastIndexRejectsCorruptChunkingVersion(t *testing.T) {
	storage, fq := newFakeQdrantStorage(t, "chunking_corrupt", 4)
	if _, err := fq.Upsert(context.Background(), &qdrant.UpsertPoints{
		CollectionName: "chunking_corrupt",
		Points: []*qdrant.PointStruct{{
			Id:      qdrant.NewID(lastIndexID()),
			Vectors: qdrant.NewVectors(0, 0, 0, 0),
			Payload: map[string]*qdrant.Value{
				"type":             qdrant.NewValueString("last_index"),
				"commit":           qdrant.NewValueString("aaaa"),
				"indexed_at":       qdrant.NewValueString(recordedIndexTime.Format(time.RFC3339Nano)),
				"chunking_version": qdrant.NewValueString("two"),
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := storage.GetLastIndex(context.Background()); err == nil {
		t.Errorf("GetLastIndex() = %+v, nil; want an error for a non-integer chunking_version", got)
	}
}

// TestQdrantStorage_LastIndexRejectsCorruptIncomplete defends against a mangled
// incomplete marker reading as false and making a partial record look complete.
func TestQdrantStorage_LastIndexRejectsCorruptIncomplete(t *testing.T) {
	storage, fq := newFakeQdrantStorage(t, "incomplete_corrupt", 4)
	if _, err := fq.Upsert(context.Background(), &qdrant.UpsertPoints{
		CollectionName: "incomplete_corrupt",
		Points: []*qdrant.PointStruct{{
			Id:      qdrant.NewID(lastIndexID()),
			Vectors: qdrant.NewVectors(0, 0, 0, 0),
			Payload: map[string]*qdrant.Value{
				"type":       qdrant.NewValueString("last_index"),
				"commit":     qdrant.NewValueString(""),
				"indexed_at": qdrant.NewValueString(recordedIndexTime.Format(time.RFC3339Nano)),
				"incomplete": qdrant.NewValueString("yes"),
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := storage.GetLastIndex(context.Background()); err == nil {
		t.Errorf("GetLastIndex() = %+v, nil; want an error for a non-boolean incomplete", got)
	}
}

// TestCheckChunkingVersion defends the compatibility rule on both backends: an empty
// index with no record may take any version; a nonempty index with no record, or a
// record with no version, is legacy version 1 (not current); a recorded version must
// equal the current one; and a record that cannot be read is an error, never a pass.
func TestCheckChunkingVersion(t *testing.T) {
	for name, newBackend := range chunkingBackends() {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			chunk := Chunk{ID: "c1", FilePath: "/a.go", Name: "A", Type: ChunkFunction, Language: "go", Content: "func A() {}"}

			cases := []struct {
				name      string
				setup     func(t *testing.T, b chunkingBackend)
				current   int
				wantOK    bool
				wantRec   int
				wantLegcy bool
			}{
				{"empty index, no record", func(*testing.T, chunkingBackend) {}, 2, true, 0, false},
				{"nonempty, no record, current 1", func(t *testing.T, b chunkingBackend) {
					mustCreate(t, b.storage, chunk)
				}, 1, true, 0, false},
				{"nonempty, no record, current 2", func(t *testing.T, b chunkingBackend) {
					mustCreate(t, b.storage, chunk)
				}, 2, false, 1, true},
				{"hash only, no record, current 2", func(t *testing.T, b chunkingBackend) {
					if err := b.storage.SetFileHash(ctx, "/a.go", "h"); err != nil {
						t.Fatal(err)
					}
				}, 2, false, 1, true},
				{"record without version, current 2", func(t *testing.T, b chunkingBackend) {
					mustSetLast(t, b.storage, LastIndex{Commit: "aaaa", IndexedAt: recordedIndexTime})
				}, 2, false, 1, true},
				{"record without version, current 1", func(t *testing.T, b chunkingBackend) {
					mustSetLast(t, b.storage, LastIndex{Commit: "aaaa", IndexedAt: recordedIndexTime})
				}, 1, true, 0, false},
				{"matching", func(t *testing.T, b chunkingBackend) {
					mustSetLast(t, b.storage, LastIndex{IndexedAt: recordedIndexTime, ChunkingVersion: 2})
				}, 2, true, 0, false},
				{"older", func(t *testing.T, b chunkingBackend) {
					mustSetLast(t, b.storage, LastIndex{IndexedAt: recordedIndexTime, ChunkingVersion: 1, ParserVersion: "v0.13.4"})
				}, 2, false, 1, false},
				{"newer", func(t *testing.T, b chunkingBackend) {
					mustSetLast(t, b.storage, LastIndex{IndexedAt: recordedIndexTime, ChunkingVersion: 4})
				}, 2, false, 4, false},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					b := newBackend(t)
					tc.setup(t, b)
					err := CheckChunkingVersion(ctx, b.storage, tc.current)
					if tc.wantOK {
						if err != nil {
							t.Fatalf("CheckChunkingVersion() = %v, want nil", err)
						}
						return
					}
					var mismatch *ChunkingVersionError
					if !errors.As(err, &mismatch) || !errors.Is(err, ErrChunkingVersionMismatch) {
						t.Fatalf("CheckChunkingVersion() = %v, want a ChunkingVersionError", err)
					}
					if mismatch.Recorded != tc.wantRec || mismatch.Current != tc.current || mismatch.Legacy != tc.wantLegcy {
						t.Errorf("mismatch = %+v, want recorded %d, current %d, legacy %v", *mismatch, tc.wantRec, tc.current, tc.wantLegcy)
					}
					if !strings.Contains(err.Error(), "llm-semantic index --force") {
						t.Errorf("error %q does not name llm-semantic index --force", err)
					}
				})
			}

			t.Run("unreadable", func(t *testing.T) {
				b := newBackend(t)
				b.breakRead(t)
				err := CheckChunkingVersion(ctx, b.storage, 1)
				if err == nil || errors.Is(err, ErrChunkingVersionMismatch) {
					t.Errorf("CheckChunkingVersion() = %v, want the read error, not a pass or a version mismatch", err)
				}
			})
		})
	}
}

func mustCreate(t *testing.T, s Storage, c Chunk) {
	t.Helper()
	if err := s.Create(context.Background(), c, []float32{1, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
}

func mustSetLast(t *testing.T, s Storage, li LastIndex) {
	t.Helper()
	if err := s.SetLastIndex(context.Background(), li); err != nil {
		t.Fatal(err)
	}
}

// TestChunkingVersionErrorMessage pins the actionable message the user sees: both
// versions, the legacy note, the parser versions when known, and the rebuild command.
func TestChunkingVersionErrorMessage(t *testing.T) {
	got := (&ChunkingVersionError{Recorded: 1, Current: 2, RecordedParser: "v0.13.4", CurrentParser: "v0.58.0"}).Error()
	want := "the index was built with chunking version 1 (gotreesitter v0.13.4), but this llm-semantic chunks with version 2 (gotreesitter v0.58.0); " +
		"updating it in place would mix old and new chunks, so nothing was written. Rebuild it with: llm-semantic index --force"
	if got != want {
		t.Errorf("Error() =\n%s\nwant\n%s", got, want)
	}
	legacy := (&ChunkingVersionError{Recorded: 1, Current: 2, Legacy: true, CurrentParser: "v0.58.0"}).Error()
	if !strings.Contains(legacy, "chunking version 1 (legacy: the index records no chunking version)") {
		t.Errorf("legacy Error() = %q, want it to say the version was inferred", legacy)
	}
}

// TestIndexManager_ChunkingMismatchRejectsIncrementalRuns is the task's "done when":
// on both backends, an index built at chunking version 1 is never updated in place by
// a binary at version 2. Non-forced index, full-scan update and git update all fail
// before writing anything (chunks, file hashes and the record are unchanged), with the
// same message naming llm-semantic index --force; a forced rebuild then succeeds and
// records version 2, after which incremental runs work again.
func TestIndexManager_ChunkingMismatchRejectsIncrementalRuns(t *testing.T) {
	messages := map[string]string{}
	for name, newBackend := range chunkingBackends() {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			gitRun(t, repo, "init")
			commitGoFile(t, repo, "one.go", "One")
			b := newBackend(t)
			ctx := context.Background()

			if _, err := managerAt(b.storage, 1).Index(ctx, repo, IndexOptions{}); err != nil {
				t.Fatalf("Index() at version 1 error = %v", err)
			}
			if got := mustLastIndex(t, b.storage); got.ChunkingVersion != 1 || got.ParserVersion != GotreesitterVersion {
				t.Fatalf("after index: record = %+v, want chunking version 1 and parser %s", *got, GotreesitterVersion)
			}

			// A change that an incremental run would pick up and write.
			commitGoFile(t, repo, "two.go", "Two")
			if err := os.WriteFile(repo+"/one.go", goSource("OneChanged"), 0644); err != nil {
				t.Fatal(err)
			}
			before := indexState(t, b.storage)
			var writesBefore map[string]int
			if b.fq != nil {
				writesBefore = writeCounts(b.fq)
			}

			v2 := managerAt(b.storage, 2)
			runs := []struct {
				name string
				run  func() error
			}{
				{"index", func() error { _, err := v2.Index(ctx, repo, IndexOptions{}); return err }},
				{"batched index", func() error { _, err := v2.Index(ctx, repo, IndexOptions{EmbedBatchSize: 8}); return err }},
				{"full-scan update", func() error { _, err := v2.Update(ctx, repo, UpdateOptions{Domain: "code"}); return err }},
				{"git update", func() error { _, err := v2.UpdateGit(ctx, repo, "HEAD~1", UpdateOptions{Domain: "code"}); return err }},
			}
			for _, r := range runs {
				err := r.run()
				if !errors.Is(err, ErrChunkingVersionMismatch) {
					t.Fatalf("%s at version 2 error = %v, want ErrChunkingVersionMismatch", r.name, err)
				}
				for _, want := range []string{"chunking version 1", "version 2", "llm-semantic index --force"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("%s error %q does not name %q", r.name, err, want)
					}
				}
				messages[name] = err.Error()
				if after := indexState(t, b.storage); after != before {
					t.Errorf("%s wrote to a rejected index:\nbefore:\n%s\nafter:\n%s", r.name, before, after)
				}
				if b.fq != nil {
					if after := writeCounts(b.fq); !reflect.DeepEqual(writesBefore, after) {
						t.Errorf("%s issued writes to a rejected index: %v -> %v", r.name, writesBefore, after)
					}
				}
			}

			// Only a forced rebuild replaces them, and it records the new version.
			if _, err := v2.Index(ctx, repo, IndexOptions{Force: true}); err != nil {
				t.Fatalf("Index(--force) at version 2 error = %v", err)
			}
			if got := mustLastIndex(t, b.storage); got.ChunkingVersion != 2 {
				t.Errorf("after --force: chunking version = %d, want 2", got.ChunkingVersion)
			}
			if _, err := v2.Update(ctx, repo, UpdateOptions{Domain: "code"}); err != nil {
				t.Errorf("Update() after the rebuild error = %v, want nil", err)
			}
		})
	}
	if messages["sqlite"] != messages["qdrant"] {
		t.Errorf("backends give different messages:\nsqlite: %s\nqdrant: %s", messages["sqlite"], messages["qdrant"])
	}
}

// TestIndexManager_LegacyIndexIsVersionOne defends the reading of an index built before
// the version was recorded: it is version 1, so today's binary (version 1) keeps
// updating it and stamps it, while a version 2 binary refuses it before writing.
func TestIndexManager_LegacyIndexIsVersionOne(t *testing.T) {
	for name, newBackend := range chunkingBackends() {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			gitRun(t, repo, "init")
			commitGoFile(t, repo, "one.go", "One")
			b := newBackend(t)
			ctx := context.Background()

			if _, err := managerAt(b.storage, 1).Index(ctx, repo, IndexOptions{}); err != nil {
				t.Fatalf("Index() error = %v", err)
			}
			b.forget(t)
			commitGoFile(t, repo, "two.go", "Two")
			before := indexState(t, b.storage)

			err := func() error {
				_, err := managerAt(b.storage, 2).Update(ctx, repo, UpdateOptions{Domain: "code"})
				return err
			}()
			var mismatch *ChunkingVersionError
			if !errors.As(err, &mismatch) || !mismatch.Legacy || mismatch.Recorded != 1 {
				t.Fatalf("Update() at version 2 on a legacy index error = %v, want a legacy version 1 mismatch", err)
			}
			if after := indexState(t, b.storage); after != before {
				t.Errorf("rejected update wrote:\nbefore:\n%s\nafter:\n%s", before, after)
			}

			if _, err := managerAt(b.storage, 1).Update(ctx, repo, UpdateOptions{Domain: "code"}); err != nil {
				t.Fatalf("Update() at version 1 on a legacy index error = %v", err)
			}
			if got := mustLastIndex(t, b.storage); got.ChunkingVersion != 1 {
				t.Errorf("after a clean update: chunking version = %d, want 1", got.ChunkingVersion)
			}
		})
	}
}

// TestIndexManager_EmptyIndexTakesCurrentVersion defends a first index: with nothing
// stored there is nothing to mix, so it is built and stamped with the current version.
func TestIndexManager_EmptyIndexTakesCurrentVersion(t *testing.T) {
	for name, newBackend := range chunkingBackends() {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			gitRun(t, repo, "init")
			commitGoFile(t, repo, "one.go", "One")
			b := newBackend(t)
			if _, err := managerAt(b.storage, 2).Index(context.Background(), repo, IndexOptions{}); err != nil {
				t.Fatalf("Index() on an empty index error = %v", err)
			}
			if got := mustLastIndex(t, b.storage); got.ChunkingVersion != 2 {
				t.Errorf("chunking version = %d, want 2", got.ChunkingVersion)
			}
		})
	}
}

// TestIndexManager_UnreadableChunkingVersionRejectsWrites defends against an unreadable
// record being treated as compatible: every incremental path fails with the read error
// and writes nothing, while a forced rebuild still replaces the index.
func TestIndexManager_UnreadableChunkingVersionRejectsWrites(t *testing.T) {
	for name, newBackend := range chunkingBackends() {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			gitRun(t, repo, "init")
			commitGoFile(t, repo, "one.go", "One")
			b := newBackend(t)
			ctx := context.Background()
			if _, err := managerAt(b.storage, 1).Index(ctx, repo, IndexOptions{}); err != nil {
				t.Fatalf("Index() error = %v", err)
			}
			commitGoFile(t, repo, "two.go", "Two")
			before := indexState(t, b.storage)

			boom := errors.New("record unreadable")
			wrapped := &lastIndexStorage{Storage: b.storage, getErr: boom}
			m := managerAt(wrapped, 1)
			for _, r := range []struct {
				name string
				run  func() error
			}{
				{"index", func() error { _, err := m.Index(ctx, repo, IndexOptions{}); return err }},
				{"full-scan update", func() error { _, err := m.Update(ctx, repo, UpdateOptions{Domain: "code"}); return err }},
				{"git update", func() error { _, err := m.UpdateGit(ctx, repo, "HEAD~1", UpdateOptions{Domain: "code"}); return err }},
			} {
				if err := r.run(); !errors.Is(err, boom) {
					t.Errorf("%s error = %v, want the read failure", r.name, err)
				}
				if after := indexState(t, b.storage); after != before {
					t.Errorf("%s wrote despite an unreadable record:\nbefore:\n%s\nafter:\n%s", r.name, before, after)
				}
			}

			// The real backend's own read failure is rejected the same way.
			b.breakRead(t)
			if _, err := managerAt(b.storage, 1).Update(ctx, repo, UpdateOptions{Domain: "code"}); err == nil || errors.Is(err, ErrChunkingVersionMismatch) {
				t.Errorf("Update() with a broken record error = %v, want the read error", err)
			}
		})
	}
}

// TestIndexManager_InterruptedVersionedForceLeavesIncompleteRecord defends the
// interrupted rebuild across a version change: a --force at version 2 that stops part
// way leaves a version 2 record marked incomplete, never a commit-bearing current one.
func TestIndexManager_InterruptedVersionedForceLeavesIncompleteRecord(t *testing.T) {
	for name, newBackend := range chunkingBackends() {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			gitRun(t, repo, "init")
			commitGoFile(t, repo, "one.go", "One")
			b := newBackend(t)
			if _, err := managerAt(b.storage, 1).Index(context.Background(), repo, IndexOptions{}); err != nil {
				t.Fatalf("Index() error = %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			bad := NewIndexManager(b.storage, &cancellingEmbedder{trackingEmbedder: trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, cancel: cancel}, goFactory())
			bad.chunkingVersion = 2
			if _, err := bad.Index(ctx, repo, IndexOptions{Force: true, EmbedBatchSize: 8}); err == nil {
				t.Fatal("Index(--force) error = nil; the test needs the run to be interrupted")
			}
			got := mustLastIndex(t, b.storage)
			if !got.Incomplete || got.Commit != "" || got.ChunkingVersion != 2 {
				t.Errorf("GetLastIndex() after an interrupted --force = %+v, want incomplete version 2 with empty commit", *got)
			}
		})
	}
}

// TestCheckChunkingVersion_UnreadableContentsIsAnError defends the no-record case: with
// no record the check must know whether the index is empty, and a failure to find out
// is an error, not an empty index that may take any version.
func TestCheckChunkingVersion_UnreadableContentsIsAnError(t *testing.T) {
	storage, fq := newFakeQdrantStorage(t, "chunking_contents", 4)
	mustCreate(t, storage, Chunk{ID: "c1", FilePath: "/a.go", Name: "A", Type: ChunkFunction, Language: "go"})
	fq.setFailure("Scroll", status.Error(codes.Unavailable, "no node"))

	if err := CheckChunkingVersion(context.Background(), storage, 2); err == nil || errors.Is(err, ErrChunkingVersionMismatch) {
		t.Errorf("CheckChunkingVersion() = %v, want the read error", err)
	}
}

// TestCheckChunkingVersion_UnsupportedRecordIsRefused defends against a backend that
// cannot record the chunking version passing the check: its version is unknown, so
// an in-place update could mix chunks of two versions. It must refuse, at any
// current version and whether or not the index holds chunks, and not as a mismatch,
// since no recorded version was compared.
func TestCheckChunkingVersion_UnsupportedRecordIsRefused(t *testing.T) {
	chunk := Chunk{ID: "c1", FilePath: "/a.go", Name: "A", Type: ChunkFunction, Language: "go", Content: "func A() {}"}
	for _, populated := range []bool{false, true} {
		for _, current := range []int{LegacyChunkingVersion, CurrentChunkingVersion} {
			storage := &lastIndexStorage{Storage: newFileStorage(t), getErr: ErrLastIndexUnsupported}
			if populated {
				mustCreate(t, storage, chunk)
			}
			err := CheckChunkingVersion(context.Background(), storage, current)
			if !errors.Is(err, ErrLastIndexUnsupported) || errors.Is(err, ErrChunkingVersionMismatch) {
				t.Errorf("populated %v, current %d: CheckChunkingVersion() = %v, want a refusal wrapping ErrLastIndexUnsupported", populated, current, err)
				continue
			}
			if !strings.Contains(err.Error(), "llm-semantic index --force") {
				t.Errorf("populated %v, current %d: error %q does not name llm-semantic index --force", populated, current, err)
			}
		}
	}
}
