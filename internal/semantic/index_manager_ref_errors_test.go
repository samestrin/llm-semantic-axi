package semantic

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// refErrStorage wraps a real sqlite storage whose StoreRefs or DeleteRefsByChunk
// fails. failChunks optionally limits the fault to one file's chunks; faults
// counts the failures, so a test can tell it injected one.
type refErrStorage struct {
	*SQLiteStorage
	failStore, failDelete bool
	failChunks            map[string]bool
	failRollback          bool
	faults                int
	rollbackFaults        int
}

func (s *refErrStorage) StoreRefs(ctx context.Context, refs []ChunkRef) error {
	fail := s.failStore && len(s.failChunks) == 0
	for _, ref := range refs {
		if s.failStore && s.failChunks[ref.ChunkID] {
			fail = true
		}
	}
	if fail {
		s.faults++
		return errFault
	}
	return s.SQLiteStorage.StoreRefs(ctx, refs)
}

func (s *refErrStorage) DeleteRefsByChunk(ctx context.Context, chunkID string) error {
	if s.failDelete && (len(s.failChunks) == 0 || s.failChunks[chunkID]) {
		s.faults++
		return errFault
	}
	return s.SQLiteStorage.DeleteRefsByChunk(ctx, chunkID)
}

func (s *refErrStorage) DeleteByFilePath(ctx context.Context, filePath string) (int, error) {
	if s.failRollback {
		s.rollbackFaults++
		return 0, errFault
	}
	return s.SQLiteStorage.DeleteByFilePath(ctx, filePath)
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

// TestIndexManager_IndexRetriesAFileWhoseRefsFailed defends the plain-index
// recovery in both indexing paths. A failed ref step must remove the new chunks
// as well as withholding the hash; otherwise the retry sees no hash, tries to
// insert the same chunk IDs, and fails the chunks table's UNIQUE constraint.
func TestIndexManager_IndexRetriesAFileWhoseRefsFailed(t *testing.T) {
	for _, batchSize := range []int{0, 100} {
		t.Run(fmt.Sprintf("EmbedBatchSize=%d", batchSize), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			file := filepath.Join(dir, "entry.go")
			embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}
			inner := newFileStorage(t)
			if err := os.WriteFile(filepath.Join(dir, "helper.go"), goSource("Helper"), 0644); err != nil {
				t.Fatal(err)
			}
			if _, err := NewIndexManager(inner, embedder, goFactory()).Index(ctx, dir, IndexOptions{}); err != nil {
				t.Fatalf("Index helper.go: %v", err)
			}

			writeGoFile(t, dir, "entry.go", callerSource("Helper"))
			failing := &refErrStorage{SQLiteStorage: inner, failStore: true}
			failed, err := NewIndexManager(failing, embedder, goFactory()).Index(ctx, dir, IndexOptions{EmbedBatchSize: batchSize})
			if err != nil {
				t.Fatalf("Index with a failing store: %v", err)
			}
			if failing.faults == 0 {
				t.Fatal("StoreRefs was never called, so nothing failed")
			}
			if len(failed.Errors) != 1 || !strings.HasPrefix(failed.Errors[0], file+": ") {
				t.Errorf("errors of the failing index = %q, want one row naming %s", failed.Errors, file)
			}
			if failed.ChunksCreated != 0 {
				t.Errorf("ChunksCreated after the ref failure = %d, want 0 after rollback", failed.ChunksCreated)
			}
			if chunks, err := inner.List(ctx, ListOptions{FilePath: file}); err != nil || len(chunks) != 0 {
				t.Errorf("entry.go chunks after the ref failure = %d (err %v), want none so a plain index can retry", len(chunks), err)
			}
			if hash, err := inner.GetFileHash(ctx, file); err != nil || hash != "" {
				t.Errorf("entry.go hash after the failing index = %q (err %v), want none", hash, err)
			}

			result, err := NewIndexManager(inner, embedder, goFactory()).Index(ctx, dir, IndexOptions{EmbedBatchSize: batchSize})
			if err != nil {
				t.Fatalf("plain Index retry: %v", err)
			}
			if result.FilesProcessed != 1 || result.FilesSkipped != 0 || len(result.Errors) != 0 {
				t.Errorf("retry processed %d files, skipped %d, errors %v; want only entry.go processed", result.FilesProcessed, result.FilesSkipped, result.Errors)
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
		})
	}
}

// TestIndexManager_FailedRefRollbackIsReported defends the last error path in
// the rollback itself: if the chunks cannot be removed, the index error must
// name both the ref failure and the failed cleanup instead of hiding either.
func TestIndexManager_FailedRefRollbackIsReported(t *testing.T) {
	for _, batchSize := range []int{0, 100} {
		t.Run(fmt.Sprintf("EmbedBatchSize=%d", batchSize), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			file := filepath.Join(dir, "entry.go")
			writeGoFile(t, dir, "entry.go", callerSource("Helper"))
			inner := newFileStorage(t)
			storage := &refErrStorage{SQLiteStorage: inner, failStore: true, failRollback: true}
			embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}

			result, err := NewIndexManager(storage, embedder, goFactory()).Index(ctx, dir, IndexOptions{EmbedBatchSize: batchSize})
			if err != nil {
				t.Fatalf("Index: %v", err)
			}
			if storage.faults != 1 || storage.rollbackFaults != 1 {
				t.Fatalf("StoreRefs faults = %d and rollback faults = %d, want one each", storage.faults, storage.rollbackFaults)
			}
			if len(result.Errors) != 1 || !strings.HasPrefix(result.Errors[0], file+": ") ||
				!strings.Contains(result.Errors[0], "failed to store references") ||
				!strings.Contains(result.Errors[0], "rolling back the new chunks also failed") {
				t.Errorf("errors = %q, want one row naming both the ref failure and the failed rollback", result.Errors)
			}
			if result.FilesProcessed != 0 || result.FilesSkipped != 1 {
				t.Errorf("processed %d files and skipped %d, want 0 and 1", result.FilesProcessed, result.FilesSkipped)
			}
			chunks, err := inner.List(ctx, ListOptions{FilePath: file})
			if err != nil {
				t.Fatalf("List retained chunks: %v", err)
			}
			if len(chunks) == 0 || result.ChunksCreated != len(chunks) {
				t.Errorf("ChunksCreated = %d with %d retained chunks, want the retained count", result.ChunksCreated, len(chunks))
			}
		})
	}
}

// hashWriteErrStorage wraps a real storage whose checkpoint write fails for one
// file through either hash-writing method.
type hashWriteErrStorage struct {
	*SQLiteStorage
	failPath       string
	failRollback   bool
	faults         int
	rollbackFaults int
}

func (s *hashWriteErrStorage) SetFileHash(ctx context.Context, filePath string, hash string) error {
	if filePath == s.failPath {
		s.faults++
		return errFault
	}
	return s.SQLiteStorage.SetFileHash(ctx, filePath, hash)
}

func (s *hashWriteErrStorage) SetFileHashWithFallback(ctx context.Context, filePath string, hash string, reason FallbackReason) error {
	if filePath == s.failPath {
		s.faults++
		return errFault
	}
	return s.SQLiteStorage.SetFileHashWithFallback(ctx, filePath, hash, reason)
}

func (s *hashWriteErrStorage) DeleteByFilePath(ctx context.Context, filePath string) (int, error) {
	if s.failRollback && filePath == s.failPath {
		s.rollbackFaults++
		return 0, errFault
	}
	return s.SQLiteStorage.DeleteByFilePath(ctx, filePath)
}

// refRestoreFaultStorage injects faults into the post-store restore path. Hash
// failures can be limited so a test can distinguish the failed checkpoint from
// the restore, and delete failure is armed by the first hash failure.
type refRestoreFaultStorage struct {
	*SQLiteStorage
	failPath            string
	hashFailures        int
	hashFaults          int
	failGet             bool
	getFaults           int
	failDeleteOnRestore bool
	deleteFaults        int
	failStore           bool
	storeFaults         int
}

func (s *refRestoreFaultStorage) failHash(filePath string) bool {
	if filePath == s.failPath && s.hashFailures > 0 {
		s.hashFailures--
		s.hashFaults++
		return true
	}
	return false
}

func (s *refRestoreFaultStorage) SetFileHash(ctx context.Context, filePath string, hash string) error {
	if s.failHash(filePath) {
		return errFault
	}
	return s.SQLiteStorage.SetFileHash(ctx, filePath, hash)
}

func (s *refRestoreFaultStorage) SetFileHashWithFallback(ctx context.Context, filePath string, hash string, reason FallbackReason) error {
	if s.failHash(filePath) {
		return errFault
	}
	return s.SQLiteStorage.SetFileHashWithFallback(ctx, filePath, hash, reason)
}

func (s *refRestoreFaultStorage) GetRefs(ctx context.Context, chunkID string) ([]ChunkRef, error) {
	if s.failGet {
		s.failGet = false
		s.getFaults++
		return nil, errFault
	}
	return s.SQLiteStorage.GetRefs(ctx, chunkID)
}

func (s *refRestoreFaultStorage) DeleteRefsByChunk(ctx context.Context, chunkID string) error {
	if s.failDeleteOnRestore && s.hashFaults > 0 {
		s.failDeleteOnRestore = false
		s.deleteFaults++
		return errFault
	}
	return s.SQLiteStorage.DeleteRefsByChunk(ctx, chunkID)
}

func (s *refRestoreFaultStorage) StoreRefs(ctx context.Context, refs []ChunkRef) error {
	if s.failStore {
		s.storeFaults++
		return errFault
	}
	return s.SQLiteStorage.StoreRefs(ctx, refs)
}

// TestIndexManager_FailedHashWriteIsReported defends both Index paths against
// counting a file as processed when its durability checkpoint was not written.
// The new chunks must be rolled back and excluded from ChunksCreated so the
// next plain index can store the same deterministic chunk IDs cleanly.
func TestIndexManager_FailedHashWriteIsReported(t *testing.T) {
	for _, batchSize := range []int{0, 100} {
		t.Run(fmt.Sprintf("EmbedBatchSize=%d", batchSize), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			inner := newFileStorage(t)
			embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}
			if err := os.WriteFile(filepath.Join(dir, "helper.go"), goSource("Helper"), 0644); err != nil {
				t.Fatal(err)
			}
			if _, err := NewIndexManager(inner, embedder, goFactory()).Index(ctx, dir, IndexOptions{}); err != nil {
				t.Fatalf("Index helper.go: %v", err)
			}
			for _, name := range []string{"a_good.go", "b_bad.go", "c_good.go"} {
				writeGoFile(t, dir, name, callerSource("Helper"))
			}
			badFile := filepath.Join(dir, "b_bad.go")
			storage := &hashWriteErrStorage{SQLiteStorage: inner, failPath: badFile}

			result, err := NewIndexManager(storage, embedder, goFactory()).Index(ctx, dir, IndexOptions{EmbedBatchSize: batchSize})
			if err != nil {
				t.Fatalf("Index: %v", err)
			}
			if storage.faults != 1 {
				t.Fatalf("SetFileHash failed %d times, want only b_bad.go to fail", storage.faults)
			}
			if len(result.Errors) != 1 || !strings.HasPrefix(result.Errors[0], badFile+": ") ||
				!strings.Contains(result.Errors[0], "failed to set file hash") || !strings.Contains(result.Errors[0], errFault.Error()) {
				t.Errorf("errors = %q, want one row naming %s with the hash-write failure and cause", result.Errors, badFile)
			}
			if result.FilesProcessed != 2 || result.FilesSkipped != 1 {
				t.Errorf("processed %d files and skipped %d, want 2 and 1", result.FilesProcessed, result.FilesSkipped)
			}
			if chunks, err := inner.List(ctx, ListOptions{FilePath: badFile}); err != nil || len(chunks) != 0 {
				t.Errorf("b_bad.go chunks = %d (err %v), want none after the hash failure", len(chunks), err)
			}
			if hash, err := inner.GetFileHash(ctx, badFile); err != nil || hash != "" {
				t.Errorf("b_bad.go hash = %q (err %v), want none", hash, err)
			}
			wantCreated := 0
			for _, name := range []string{"a_good.go", "c_good.go"} {
				file := filepath.Join(dir, name)
				content, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				if hash, err := inner.GetFileHash(ctx, file); err != nil || hash != hashContent(string(content)) {
					t.Errorf("%s hash = %q (err %v), want its content's", name, hash, err)
				}
				chunks, err := inner.List(ctx, ListOptions{FilePath: file})
				if err != nil {
					t.Fatalf("List %s: %v", name, err)
				}
				wantCreated += len(chunks)
			}
			if result.ChunksCreated != wantCreated {
				t.Errorf("ChunksCreated = %d, want %d chunks actually retained for the good files", result.ChunksCreated, wantCreated)
			}

			retry, err := NewIndexManager(inner, embedder, goFactory()).Index(ctx, dir, IndexOptions{EmbedBatchSize: batchSize})
			if err != nil {
				t.Fatalf("plain Index retry: %v", err)
			}
			if retry.FilesProcessed != 1 || retry.FilesUnchanged != 3 || retry.FilesSkipped != 0 || len(retry.Errors) != 0 {
				t.Errorf("retry processed %d, unchanged %d, skipped %d, errors %v; want only b_bad.go processed", retry.FilesProcessed, retry.FilesUnchanged, retry.FilesSkipped, retry.Errors)
			}
			chunks, err := inner.List(ctx, ListOptions{FilePath: badFile})
			if err != nil {
				t.Fatalf("List b_bad.go after retry: %v", err)
			}
			if len(chunks) == 0 || retry.ChunksCreated != len(chunks) {
				t.Errorf("retry ChunksCreated = %d with %d stored chunks, want the stored count", retry.ChunksCreated, len(chunks))
			}
			content, err := os.ReadFile(badFile)
			if err != nil {
				t.Fatal(err)
			}
			if hash, err := inner.GetFileHash(ctx, badFile); err != nil || hash != hashContent(string(content)) {
				t.Errorf("b_bad.go hash after retry = %q (err %v), want its content's", hash, err)
			}
		})
	}
}

// TestIndexManager_FailedHashRollbackIsReported defends the hash-error cleanup
// path: a failed rollback is included in the error, and chunks that remain are
// still included in ChunksCreated rather than being reported as rolled back.
func TestIndexManager_FailedHashRollbackIsReported(t *testing.T) {
	for _, batchSize := range []int{0, 100} {
		t.Run(fmt.Sprintf("EmbedBatchSize=%d", batchSize), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			file := filepath.Join(dir, "entry.go")
			writeGoFile(t, dir, "entry.go", callerSource("Helper"))
			inner := newFileStorage(t)
			storage := &hashWriteErrStorage{SQLiteStorage: inner, failPath: file, failRollback: true}
			embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}

			result, err := NewIndexManager(storage, embedder, goFactory()).Index(ctx, dir, IndexOptions{EmbedBatchSize: batchSize})
			if err != nil {
				t.Fatalf("Index: %v", err)
			}
			if storage.faults != 1 || storage.rollbackFaults != 1 {
				t.Fatalf("hash faults = %d and rollback faults = %d, want one each", storage.faults, storage.rollbackFaults)
			}
			if len(result.Errors) != 1 || !strings.HasPrefix(result.Errors[0], file+": ") ||
				!strings.Contains(result.Errors[0], "failed to set file hash") ||
				!strings.Contains(result.Errors[0], "rolling back the new chunks also failed") {
				t.Errorf("errors = %q, want one row naming both the hash failure and the failed rollback", result.Errors)
			}
			if result.FilesProcessed != 0 || result.FilesSkipped != 1 {
				t.Errorf("processed %d files and skipped %d, want 0 and 1", result.FilesProcessed, result.FilesSkipped)
			}
			chunks, err := inner.List(ctx, ListOptions{FilePath: file})
			if err != nil {
				t.Fatalf("List retained chunks: %v", err)
			}
			if len(chunks) == 0 || result.ChunksCreated != len(chunks) {
				t.Errorf("ChunksCreated = %d with %d retained chunks, want the retained count", result.ChunksCreated, len(chunks))
			}
		})
	}
}

// TestIndexManager_CrossFileBatchingFailedRefsAreReported defends the batched
// index path against committing a failed file's hash, retaining its chunks, or
// aborting the other files in its batch for any of the three ref-step failures.
func TestIndexManager_CrossFileBatchingFailedRefsAreReported(t *testing.T) {
	for _, step := range []struct {
		name                               string
		failDelete, failExtract, failStore bool
		want                               string
	}{
		{name: "DeleteRefsByChunk", failDelete: true, want: "failed to delete old references"},
		{name: "ExtractRefs", failExtract: true, want: "failed to extract references"},
		{name: "StoreRefs", failStore: true, want: "failed to store references"},
	} {
		t.Run(step.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			for _, name := range []string{"a_good.go", "b_bad.go", "c_good.go"} {
				writeGoFile(t, dir, name, callerSource("Helper"))
			}
			badFile := filepath.Join(dir, "b_bad.go")
			badChunks, err := NewGoChunker().Chunk(badFile, []byte(callerSource("Helper")))
			if err != nil {
				t.Fatalf("Chunk b_bad.go: %v", err)
			}
			failChunks := make(map[string]bool, len(badChunks))
			for _, chunk := range badChunks {
				failChunks[chunk.ID] = true
			}
			inner := newFileStorage(t)
			storage := &refErrStorage{SQLiteStorage: inner, failStore: step.failStore, failDelete: step.failDelete, failChunks: failChunks}
			chunker := &refErrChunker{GoChunker: NewGoChunker(), failPath: badFile}
			factory := goFactory()
			if step.failExtract {
				factory.Register("go", chunker)
			}
			embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}

			result, err := NewIndexManager(storage, embedder, factory).Index(ctx, dir, IndexOptions{EmbedBatchSize: 100})
			if err != nil {
				t.Fatalf("Index: %v", err)
			}
			if storage.faults+chunker.faults != 1 {
				t.Fatalf("%s failed %d times, want only b_bad.go to fail once", step.name, storage.faults+chunker.faults)
			}
			if len(result.Errors) != 1 || !strings.HasPrefix(result.Errors[0], badFile+": ") ||
				!strings.Contains(result.Errors[0], step.want) || !strings.Contains(result.Errors[0], errFault.Error()) {
				t.Errorf("errors = %q, want one row naming %s with %q and %q", result.Errors, badFile, step.want, errFault)
			}
			if result.FilesProcessed != 2 || result.FilesSkipped != 1 {
				t.Errorf("processed %d files and skipped %d, want 2 and 1", result.FilesProcessed, result.FilesSkipped)
			}
			if chunks, err := inner.List(ctx, ListOptions{FilePath: badFile}); err != nil || len(chunks) != 0 {
				t.Errorf("b_bad.go chunks = %d (err %v), want none after rollback", len(chunks), err)
			}
			if hash, err := inner.GetFileHash(ctx, badFile); err != nil || hash != "" {
				t.Errorf("b_bad.go hash = %q (err %v), want none", hash, err)
			}
			wantCreated := 0
			for _, name := range []string{"a_good.go", "c_good.go"} {
				file := filepath.Join(dir, name)
				content, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				if hash, err := inner.GetFileHash(ctx, file); err != nil || hash != hashContent(string(content)) {
					t.Errorf("%s hash = %q (err %v), want its content's", name, hash, err)
				}
				chunks, err := inner.List(ctx, ListOptions{FilePath: file})
				if err != nil {
					t.Fatalf("List %s: %v", name, err)
				}
				wantCreated += len(chunks)
			}
			if result.ChunksCreated != wantCreated {
				t.Errorf("ChunksCreated = %d, want %d chunks actually retained for the good files", result.ChunksCreated, wantCreated)
			}
		})
	}
}

// refFailOnceStorage fails one ref write, then lets the rollback use the real
// storage. A persistent fault cannot prove that recovery restores the old rows.
type refFailOnceStorage struct {
	*SQLiteStorage
	failStore       bool
	failDeleteChunk string
	storeFaults     int
	deleteFaults    int
}

func (s *refFailOnceStorage) StoreRefs(ctx context.Context, refs []ChunkRef) error {
	if s.failStore {
		s.failStore = false
		s.storeFaults++
		return errFault
	}
	return s.SQLiteStorage.StoreRefs(ctx, refs)
}

func (s *refFailOnceStorage) DeleteRefsByChunk(ctx context.Context, chunkID string) error {
	if s.failDeleteChunk == chunkID {
		s.failDeleteChunk = ""
		s.deleteFaults++
		return errFault
	}
	return s.SQLiteStorage.DeleteRefsByChunk(ctx, chunkID)
}

func storedFileRefs(t *testing.T, storage *SQLiteStorage, filePath string) []ChunkRef {
	t.Helper()
	chunks, err := storage.List(context.Background(), ListOptions{FilePath: filePath})
	if err != nil {
		t.Fatalf("List chunks for %s: %v", filePath, err)
	}
	var refs []ChunkRef
	for _, chunk := range chunks {
		got, err := storage.GetRefs(context.Background(), chunk.ID)
		if err != nil {
			t.Fatalf("GetRefs(%s): %v", chunk.ID, err)
		}
		refs = append(refs, got...)
	}
	sort.Slice(refs, func(i, j int) bool {
		a, b := refs[i], refs[j]
		ak := strings.Join([]string{a.ChunkID, string(a.RefType), a.RefName, a.RefTargetID, a.Receiver}, "\x00")
		bk := strings.Join([]string{b.ChunkID, string(b.RefType), b.RefName, b.RefTargetID, b.Receiver}, "\x00")
		return ak < bk
	})
	return refs
}

// TestIndexManager_FailedRefStepPreservesOldEdges defends the last good call
// graph when a ref refresh fails. extractAndStoreRefs deleted the old refs before
// extraction, and replacing chunks can remove the chunk an old ref belongs to.
// Every failure mode must therefore restore the exact old edge set, both in a
// full-scan Update and in UpdateGit's restoreFile path. Renaming the second
// function also checks that a changed chunk ID does not change the restored
// file's edge set.
func TestIndexManager_FailedRefStepPreservesOldEdges(t *testing.T) {
	before := "package sample\n\nfunc First() {\n\tBefore()\n}\n\nfunc Second() {\n\tEarlier()\n}\n"
	after := "package sample\n\nfunc First() {\n\tAfter()\n}\n\nfunc Renamed() {\n\tLater()\n}\n"
	for _, path := range []struct {
		name string
		git  bool
		run  func(context.Context, *IndexManager, string) (*UpdateResult, error)
	}{
		{name: "Update", run: func(ctx context.Context, mgr *IndexManager, dir string) (*UpdateResult, error) {
			return mgr.Update(ctx, dir, UpdateOptions{})
		}},
		{name: "UpdateGit", git: true, run: func(ctx context.Context, mgr *IndexManager, dir string) (*UpdateResult, error) {
			return mgr.UpdateGit(ctx, dir, "HEAD~1", UpdateOptions{})
		}},
	} {
		for _, step := range []struct {
			name        string
			failStore   bool
			failDelete  bool
			failExtract bool
			want        string
		}{
			{name: "StoreRefs", failStore: true, want: "failed to store references"},
			{name: "DeleteRefsByChunk on a later chunk", failDelete: true, want: "failed to delete old references"},
			{name: "ExtractRefs", failExtract: true, want: "failed to extract references"},
		} {
			t.Run(path.name+"/"+step.name, func(t *testing.T) {
				ctx := context.Background()
				dir := t.TempDir()
				if path.git {
					gitRun(t, dir, "init", "-q")
				}
				writeGoFile(t, dir, "entry.go", before)
				if path.git {
					gitRun(t, dir, "add", "entry.go")
					gitRun(t, dir, "commit", "-m", "initial calls")
				}
				inner := newFileStorage(t)
				embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}
				indexed, err := NewIndexManager(inner, embedder, goFactory()).Index(ctx, dir, IndexOptions{})
				if err != nil || len(indexed.Errors) != 0 {
					t.Fatalf("initial Index = %+v, %v; want no errors", indexed, err)
				}
				file := filepath.Join(dir, "entry.go")
				oldRefs := storedFileRefs(t, inner, file)
				if len(oldRefs) != 2 {
					t.Fatalf("initial refs = %+v, want the two old calls", oldRefs)
				}
				oldHash, err := inner.GetFileHash(ctx, file)
				if err != nil || oldHash == "" {
					t.Fatalf("initial hash = %q, %v; want one", oldHash, err)
				}

				writeGoFile(t, dir, "entry.go", after)
				afterChunks, err := NewGoChunker().Chunk(file, []byte(after))
				if err != nil {
					t.Fatalf("Chunk updated source: %v", err)
				}
				var laterChunkID string
				for _, chunk := range afterChunks {
					if chunk.Name == "Renamed" {
						laterChunkID = chunk.ID
					}
				}
				if laterChunkID == "" {
					t.Fatal("updated source has no Renamed chunk")
				}
				if path.git {
					gitRun(t, dir, "add", "entry.go")
					gitRun(t, dir, "commit", "-m", "change calls")
				}
				storage := &refFailOnceStorage{SQLiteStorage: inner, failStore: step.failStore}
				if step.failDelete {
					storage.failDeleteChunk = laterChunkID
				}
				chunker := &refErrChunker{GoChunker: NewGoChunker(), failPath: file}
				factory := goFactory()
				if step.failExtract {
					factory.Register("go", chunker)
				}
				result, err := path.run(ctx, NewIndexManager(storage, embedder, factory), dir)
				if err != nil {
					t.Fatalf("%s: %v", path.name, err)
				}
				if result.FilesSkipped != 1 || len(result.Errors) != 1 || !strings.Contains(result.Errors[0], step.want) {
					t.Errorf("skipped %d, errors %q; want one skipped file with %q", result.FilesSkipped, result.Errors, step.want)
				}
				if faults := storage.storeFaults + storage.deleteFaults + chunker.faults; faults != 1 {
					t.Errorf("injected faults = %d, want exactly one", faults)
				}
				if got := storedFileRefs(t, inner, file); !reflect.DeepEqual(got, oldRefs) {
					t.Errorf("refs after failed update = %+v, want the old edges %+v", got, oldRefs)
				}
				if hash, err := inner.GetFileHash(ctx, file); err != nil || hash != oldHash {
					t.Errorf("hash after failed update = %q, %v; want old hash %q", hash, err, oldHash)
				}
			})
		}
	}
}

// TestIndexManager_UpdateGitFailedHashRestoresOldRefs defends the restore that
// runs only after new refs were stored successfully. A checkpoint failure must
// remove those new refs even when the old file had none, and must put back the
// old edge set when it had refs. Disabling restoreFile's ref block fails both.
func TestIndexManager_UpdateGitFailedHashRestoresOldRefs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before string
	}{
		{name: "old file had refs", before: "package sample\n\nfunc First() {\n\tBefore()\n}\n"},
		{name: "old file had no refs", before: "package sample\n\nfunc First() {}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			gitRun(t, dir, "init", "-q")
			writeGoFile(t, dir, "entry.go", tc.before)
			gitRun(t, dir, "add", "entry.go")
			gitRun(t, dir, "commit", "-m", "initial calls")
			inner := newFileStorage(t)
			embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}
			indexed, err := NewIndexManager(inner, embedder, goFactory()).Index(ctx, dir, IndexOptions{})
			if err != nil || len(indexed.Errors) != 0 {
				t.Fatalf("initial Index = %+v, %v; want no errors", indexed, err)
			}
			file := filepath.Join(dir, "entry.go")
			oldRefs := storedFileRefs(t, inner, file)
			oldHash, err := inner.GetFileHash(ctx, file)
			if err != nil || oldHash == "" {
				t.Fatalf("initial hash = %q, %v; want one", oldHash, err)
			}

			writeGoFile(t, dir, "entry.go", "package sample\n\nfunc First() {\n\tAfter()\n}\n")
			gitRun(t, dir, "add", "entry.go")
			gitRun(t, dir, "commit", "-m", "change calls")
			storage := &refRestoreFaultStorage{SQLiteStorage: inner, failPath: file, hashFailures: 1}
			result, err := NewIndexManager(storage, embedder, goFactory()).UpdateGit(ctx, dir, "HEAD~1", UpdateOptions{})
			if err != nil {
				t.Fatalf("UpdateGit: %v", err)
			}
			if storage.hashFaults != 1 || result.FilesSkipped != 1 || len(result.Errors) != 1 ||
				!strings.Contains(result.Errors[0], "failed to set file hash") {
				t.Fatalf("hash faults = %d, skipped = %d, errors = %q; want one checkpoint failure", storage.hashFaults, result.FilesSkipped, result.Errors)
			}
			if got := storedFileRefs(t, inner, file); !reflect.DeepEqual(got, oldRefs) {
				t.Errorf("refs after failed checkpoint = %+v, want the old edges %+v", got, oldRefs)
			}
			if hash, err := inner.GetFileHash(ctx, file); err != nil || hash != oldHash {
				t.Errorf("hash after failed checkpoint = %q, %v; want old hash %q", hash, err, oldHash)
			}
		})
	}
}

// TestIndexManager_RefRestoreErrorsAreReported defends the new read and rollback
// error branches: a snapshot read failure must be named, and a restore failure
// must be combined with the checkpoint or ref-store error that caused it.
func TestIndexManager_RefRestoreErrorsAreReported(t *testing.T) {
	for _, tc := range []struct {
		name                string
		hashFailures        int
		failGet             bool
		failDeleteOnRestore bool
		failStore           bool
		want                []string
	}{
		{name: "snapshot GetRefs", failGet: true, want: []string{"failed to read old references", errFault.Error()}},
		{name: "restore delete and old hash", hashFailures: 2, failDeleteOnRestore: true, want: []string{
			"failed to set file hash", "failed to delete references while restoring", "restoring the old hash also failed",
		}},
		{name: "ref rollback store", failStore: true, want: []string{"failed to store references", "restoring old references also failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			gitRun(t, dir, "init", "-q")
			writeGoFile(t, dir, "entry.go", "package sample\n\nfunc First() {\n\tBefore()\n}\n")
			gitRun(t, dir, "add", "entry.go")
			gitRun(t, dir, "commit", "-m", "initial calls")
			inner := newFileStorage(t)
			embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}
			indexed, err := NewIndexManager(inner, embedder, goFactory()).Index(ctx, dir, IndexOptions{})
			if err != nil || len(indexed.Errors) != 0 {
				t.Fatalf("initial Index = %+v, %v; want no errors", indexed, err)
			}
			file := filepath.Join(dir, "entry.go")
			writeGoFile(t, dir, "entry.go", "package sample\n\nfunc First() {\n\tAfter()\n}\n")
			gitRun(t, dir, "add", "entry.go")
			gitRun(t, dir, "commit", "-m", "change calls")
			storage := &refRestoreFaultStorage{
				SQLiteStorage: inner, failPath: file, hashFailures: tc.hashFailures,
				failGet: tc.failGet, failDeleteOnRestore: tc.failDeleteOnRestore, failStore: tc.failStore,
			}
			result, err := NewIndexManager(storage, embedder, goFactory()).UpdateGit(ctx, dir, "HEAD~1", UpdateOptions{})
			if err != nil {
				t.Fatalf("UpdateGit: %v", err)
			}
			if result.FilesSkipped != 1 || len(result.Errors) != 1 {
				t.Fatalf("skipped = %d, errors = %q; want one skipped file", result.FilesSkipped, result.Errors)
			}
			for _, want := range tc.want {
				if !strings.Contains(result.Errors[0], want) {
					t.Errorf("error = %q, want it to contain %q", result.Errors[0], want)
				}
			}
			if tc.failGet && storage.getFaults != 1 {
				t.Errorf("GetRefs faults = %d, want one", storage.getFaults)
			}
			if tc.failDeleteOnRestore && (storage.deleteFaults != 1 || storage.hashFaults != 2) {
				t.Errorf("delete faults = %d and hash faults = %d, want one and two", storage.deleteFaults, storage.hashFaults)
			}
			if tc.failStore && storage.storeFaults < 2 {
				t.Errorf("StoreRefs faults = %d, want the initial store and rollback both to fail", storage.storeFaults)
			}
		})
	}
}
