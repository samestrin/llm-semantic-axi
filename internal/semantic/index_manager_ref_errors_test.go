package semantic

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// refErrStorage wraps a real sqlite storage whose StoreRefs or DeleteRefsByChunk
// always fails. faults counts the failures, so a test can tell it injected one.
type refErrStorage struct {
	*SQLiteStorage
	failStore, failDelete bool
	faults                int
}

func (s *refErrStorage) StoreRefs(ctx context.Context, refs []ChunkRef) error {
	if s.failStore {
		s.faults++
		return errFault
	}
	return s.SQLiteStorage.StoreRefs(ctx, refs)
}

func (s *refErrStorage) DeleteRefsByChunk(ctx context.Context, chunkID string) error {
	if s.failDelete {
		s.faults++
		return errFault
	}
	return s.SQLiteStorage.DeleteRefsByChunk(ctx, chunkID)
}

// refErrChunker chunks Go as usual, but its ExtractRefs fails for every file,
// or only for failPath when one is set.
type refErrChunker struct {
	*GoChunker
	failPath string
	faults   int
}

func (c *refErrChunker) ExtractRefs(path string, content []byte, chunks []Chunk) ([]ChunkRef, error) {
	if c.failPath == "" || path == c.failPath {
		c.faults++
		return nil, errFault
	}
	return c.GoChunker.ExtractRefs(path, content, chunks)
}

// callerSource is a Go file whose function Entry calls callee.
func callerSource(callee string) string {
	return "package sample\n\nfunc Entry() {\n\t" + callee + "()\n}\n"
}

// TestIndexManager_FailedRefsAreReported defends against a file indexed without
// its call edges being reported as done. extractAndStoreRefs discarded every
// error, and the file's hash was then committed, so index named no problem,
// index-update never retried the file, and callers answered "none" for a call
// that is in the source. Each failing step must name the file and the step, and
// leave the stored hash as it was: absent for a new file, the old one for a
// changed file.
func TestIndexManager_FailedRefsAreReported(t *testing.T) {
	type outcome struct {
		errors        []string
		done, skipped int
	}
	index := func(t *testing.T, mgr *IndexManager, dir string) outcome {
		t.Helper()
		result, err := mgr.Index(context.Background(), dir, IndexOptions{})
		if err != nil {
			t.Fatalf("Index: %v", err)
		}
		return outcome{result.Errors, result.FilesProcessed, result.FilesSkipped}
	}
	update := func(t *testing.T, mgr *IndexManager, dir string) outcome {
		t.Helper()
		result, err := mgr.Update(context.Background(), dir, UpdateOptions{})
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
		return outcome{result.Errors, result.FilesUpdated, result.FilesSkipped}
	}

	for _, step := range []struct {
		name                               string
		failDelete, failExtract, failStore bool
		want                               string
	}{
		{name: "DeleteRefsByChunk", failDelete: true, want: "failed to delete old references"},
		{name: "ExtractRefs", failExtract: true, want: "failed to extract references"},
		{name: "StoreRefs", failStore: true, want: "failed to store references"},
	} {
		for _, path := range []struct {
			name    string
			changed bool
			run     func(*testing.T, *IndexManager, string) outcome
		}{
			{"index new file", false, index},
			{"update changed file", true, update},
		} {
			t.Run(step.name+"/"+path.name, func(t *testing.T) {
				ctx := context.Background()
				dir := t.TempDir()
				file := filepath.Join(dir, "entry.go")
				embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}
				inner := newFileStorage(t)

				oldHash := ""
				if path.changed {
					writeGoFile(t, dir, "entry.go", callerSource("Before"))
					if got := index(t, NewIndexManager(inner, embedder, goFactory()), dir); got.done != 1 || len(got.errors) != 0 {
						t.Fatalf("first index processed %d files with errors %v, want 1 and none", got.done, got.errors)
					}
					var err error
					if oldHash, err = inner.GetFileHash(ctx, file); err != nil || oldHash == "" {
						t.Fatalf("entry.go has no stored hash (%q, %v)", oldHash, err)
					}
				}
				writeGoFile(t, dir, "entry.go", callerSource("After"))

				storage := &refErrStorage{SQLiteStorage: inner, failStore: step.failStore, failDelete: step.failDelete}
				chunker := &refErrChunker{GoChunker: NewGoChunker()}
				factory := goFactory()
				if step.failExtract {
					factory.Register("go", chunker)
				}
				got := path.run(t, NewIndexManager(storage, embedder, factory), dir)

				if storage.faults+chunker.faults == 0 {
					t.Fatalf("%s was never called, so nothing failed", step.name)
				}
				if len(got.errors) != 1 || !strings.HasPrefix(got.errors[0], file+": ") ||
					!strings.Contains(got.errors[0], step.want) || !strings.Contains(got.errors[0], errFault.Error()) {
					t.Errorf("errors = %q, want one row naming %s with %q and %q", got.errors, file, step.want, errFault)
				}
				if got.done != 0 || got.skipped != 1 {
					t.Errorf("counted %d files done and %d skipped, want 0 and 1", got.done, got.skipped)
				}
				if hash, err := inner.GetFileHash(ctx, file); err != nil || hash != oldHash {
					t.Errorf("entry.go hash = %q (err %v), want it left at %q so the next update retries the file", hash, err, oldHash)
				}
			})
		}
	}
}

// TestIndexManager_UpdateRetriesAFileWhoseRefsFailed defends the recovery: the
// hash of a file whose edges failed to store was committed, so every later
// index-update skipped it as unchanged and its edges stayed missing for good.
// Another file is indexed cleanly first, so the retry runs against an index whose
// record is complete.
func TestIndexManager_UpdateRetriesAFileWhoseRefsFailed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	file := filepath.Join(dir, "entry.go")
	embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}
	inner := newFileStorage(t)
	if err := os.WriteFile(filepath.Join(dir, "helper.go"), goSource("Helper"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewIndexManager(inner, embedder, goFactory()).Index(ctx, dir, IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	writeGoFile(t, dir, "entry.go", callerSource("Helper"))
	failing := &refErrStorage{SQLiteStorage: inner, failStore: true}
	failed, err := NewIndexManager(failing, embedder, goFactory()).Index(ctx, dir, IndexOptions{})
	if err != nil {
		t.Fatalf("Index with a failing store: %v", err)
	}
	if failing.faults == 0 {
		t.Fatal("StoreRefs was never called, so nothing failed")
	}
	if len(failed.Errors) != 1 || !strings.HasPrefix(failed.Errors[0], file+": ") {
		t.Errorf("errors of the failing index = %q, want one row naming %s", failed.Errors, file)
	}
	if hash, err := inner.GetFileHash(ctx, file); err != nil || hash != "" {
		t.Errorf("entry.go hash after the failing index = %q (err %v), want none", hash, err)
	}

	result, err := NewIndexManager(inner, embedder, goFactory()).Update(ctx, dir, UpdateOptions{})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if result.FilesUpdated != 1 || len(result.Errors) != 0 {
		t.Errorf("Update updated %d files with errors %v, want only entry.go reprocessed and none", result.FilesUpdated, result.Errors)
	}
	edges, err := inner.GetRefsByName(ctx, "Entry")
	if err != nil {
		t.Fatalf("GetRefsByName(Entry): %v", err)
	}
	if len(edges) != 1 || edges[0].RefType != RefCalls || edges[0].RefName != "Helper" {
		t.Errorf("Entry's edges after the retry = %+v, want its one call to Helper", edges)
	}
	content, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if hash, err := inner.GetFileHash(ctx, file); err != nil || hash != hashContent(string(content)) {
		t.Errorf("entry.go hash after the retry = %q (err %v), want its content's", hash, err)
	}
}

// TestIndexManager_UpdateRetriesAFailedFileOfAFirstIndex defends the same recovery when
// the failure was in the first index of an empty store: that index recorded no chunking
// version, so Update refused it as a legacy index and demanded --force.
func TestIndexManager_UpdateRetriesAFailedFileOfAFirstIndex(t *testing.T) {
	for name, opts := range map[string]IndexOptions{"per file": {}, "batched": {EmbedBatchSize: 1}} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			writeGoFile(t, dir, "entry.go", callerSource("Helper"))
			file := filepath.Join(dir, "entry.go")
			embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}
			inner := newFileStorage(t)

			failing := &refErrStorage{SQLiteStorage: inner, failStore: true}
			failed, err := NewIndexManager(failing, embedder, goFactory()).Index(ctx, dir, opts)
			if err != nil || len(failed.Errors) != 1 {
				t.Fatalf("first Index() = %+v, %v; the test needs one failed file", failed, err)
			}

			result, err := NewIndexManager(inner, embedder, goFactory()).Update(ctx, dir, UpdateOptions{})
			if err != nil {
				t.Fatalf("Update: %v", err)
			}
			if len(result.Errors) != 0 {
				t.Errorf("Update errors = %q, want none", result.Errors)
			}
			assertStoredHash(t, inner, file)
			edges, err := inner.GetRefsByName(ctx, "Entry")
			if err != nil || len(edges) != 1 || edges[0].RefName != "Helper" {
				t.Errorf("Entry's edges after the retry = %+v (err %v), want its one call to Helper", edges, err)
			}
			if got := mustLastIndex(t, inner); got.Incomplete {
				t.Errorf("record after the update = %+v, want it complete", *got)
			}
		})
	}
}

// TestIndexManager_CrossFileBatchingFailedRefsAreReported defends the batched
// index path against committing a failed file's hash and against aborting the
// other files in its batch. Epic 67 added reference extraction here after T1
// was written, so this path needs the same failure reporting as per-file index.
func TestIndexManager_CrossFileBatchingFailedRefsAreReported(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	for _, name := range []string{"a_good.go", "b_bad.go", "c_good.go"} {
		writeGoFile(t, dir, name, callerSource("Helper"))
	}
	badFile := filepath.Join(dir, "b_bad.go")
	inner := newFileStorage(t)
	chunker := &refErrChunker{GoChunker: NewGoChunker(), failPath: badFile}
	factory := goFactory()
	factory.Register("go", chunker)
	embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}

	result, err := NewIndexManager(inner, embedder, factory).Index(ctx, dir, IndexOptions{EmbedBatchSize: 100})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if chunker.faults != 1 {
		t.Fatalf("ExtractRefs failed %d times, want only b_bad.go to fail", chunker.faults)
	}
	if len(result.Errors) != 1 || !strings.HasPrefix(result.Errors[0], badFile+": ") ||
		!strings.Contains(result.Errors[0], "failed to extract references") || !strings.Contains(result.Errors[0], errFault.Error()) {
		t.Errorf("errors = %q, want one row naming %s with the extraction failure and cause", result.Errors, badFile)
	}
	if result.FilesProcessed != 2 || result.FilesSkipped != 1 {
		t.Errorf("processed %d files and skipped %d, want 2 and 1", result.FilesProcessed, result.FilesSkipped)
	}
	if hash, err := inner.GetFileHash(ctx, badFile); err != nil || hash != "" {
		t.Errorf("b_bad.go hash = %q (err %v), want none", hash, err)
	}
	for _, name := range []string{"a_good.go", "c_good.go"} {
		file := filepath.Join(dir, name)
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if hash, err := inner.GetFileHash(ctx, file); err != nil || hash != hashContent(string(content)) {
			t.Errorf("%s hash = %q (err %v), want its content's", name, hash, err)
		}
	}
}
