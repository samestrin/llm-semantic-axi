package semantic

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// goSource returns a small compilable Go file with one function of the given name.
func goSource(fnName string) []byte {
	return []byte("package sample\n\nfunc " + fnName + "(a, b int) int {\n\treturn a + b\n}\n")
}

// newFileStorage returns a file-backed SQLiteStorage; the index manager writes from
// several goroutines, which a ":memory:" database cannot share across pooled connections.
func newFileStorage(t *testing.T) *SQLiteStorage {
	t.Helper()
	storage, err := NewSQLiteStorage(filepath.Join(t.TempDir(), "index.db"), 4)
	if err != nil {
		t.Fatalf("failed to create storage: %v", err)
	}
	t.Cleanup(func() { _ = storage.Close() })
	return storage
}

func goFactory() *ChunkerFactory {
	factory := NewChunkerFactory()
	factory.Register("go", NewGoChunker())
	return factory
}

// TestIndexManager_CrossFileBatching pins the EmbedBatchSize path: chunks from several
// files are grouped into embed batches of at least the requested size, every chunk still
// lands in storage, and the per-file hashes are committed so a re-run skips the files.
func TestIndexManager_CrossFileBatching(t *testing.T) {
	tmpDir := t.TempDir()
	for _, name := range []string{"one.go", "two.go", "three.go", "four.go"} {
		fn := strings.TrimSuffix(name, ".go")
		if err := os.WriteFile(filepath.Join(tmpDir, name), goSource("Fn"+fn), 0644); err != nil {
			t.Fatalf("failed to write %s: %v", name, err)
		}
	}

	storage := newFileStorage(t)
	embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}
	mgr := NewIndexManager(storage, embedder, goFactory())
	ctx := context.Background()

	var progressEvents, uploadEvents int
	result, err := mgr.Index(ctx, tmpDir, IndexOptions{
		EmbedBatchSize:   2,
		OnProgress:       func(ProgressEvent) { progressEvents++ },
		OnUploadProgress: func(UploadProgressEvent) { uploadEvents++ },
	})
	if err != nil {
		t.Fatalf("Index() error = %v", err)
	}

	if result.FilesProcessed != 4 {
		t.Errorf("FilesProcessed = %d, want 4", result.FilesProcessed)
	}
	// Each file is one function and its package clause window (Epic 59 T2).
	if result.ChunksCreated != 8 {
		t.Errorf("ChunksCreated = %d, want 8 (one function and one package window per file)", result.ChunksCreated)
	}
	if progressEvents != 4 {
		t.Errorf("OnProgress fired %d times, want once per file", progressEvents)
	}
	if uploadEvents == 0 {
		t.Error("OnUploadProgress never fired for a cross-file batched index")
	}

	// A batch is cut once it holds EmbedBatchSize chunks, so 8 chunks make 4 calls of 2.
	sizes := embedder.CallSizes()
	if len(sizes) != 4 {
		t.Fatalf("EmbedBatch called %d times with sizes %v, want 4 calls", len(sizes), sizes)
	}
	for _, s := range sizes {
		if s != 2 {
			t.Errorf("embed batch size = %d, want 2 (EmbedBatchSize)", s)
		}
	}

	stored, err := storage.List(ctx, ListOptions{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(stored) != 8 {
		t.Errorf("storage holds %d chunks, want 8", len(stored))
	}

	// Hashes were committed, so a second run without Force re-indexes nothing.
	second, err := mgr.Index(ctx, tmpDir, IndexOptions{EmbedBatchSize: 2})
	if err != nil {
		t.Fatalf("second Index() error = %v", err)
	}
	if second.FilesUnchanged != 4 {
		t.Errorf("FilesUnchanged = %d on a re-run, want 4", second.FilesUnchanged)
	}
	if second.ChunksCreated != 0 {
		t.Errorf("ChunksCreated = %d on a re-run, want 0", second.ChunksCreated)
	}
}

// TestIndexManager_CrossFileBatching_ParallelSubBatches pins the parallel upload branch:
// with BatchSize and Parallel both set the chunks are split into concurrent CreateBatch
// calls, and every chunk must still arrive exactly once.
func TestIndexManager_CrossFileBatching_ParallelSubBatches(t *testing.T) {
	tmpDir := t.TempDir()
	for i := 0; i < 6; i++ {
		name := filepath.Join(tmpDir, string(rune('a'+i))+".go")
		if err := os.WriteFile(name, goSource("Fn"+string(rune('A'+i))), 0644); err != nil {
			t.Fatalf("failed to write %s: %v", name, err)
		}
	}

	storage := newFileStorage(t)
	mgr := NewIndexManager(storage, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())
	ctx := context.Background()

	result, err := mgr.Index(ctx, tmpDir, IndexOptions{
		EmbedBatchSize: 6,
		BatchSize:      2,
		Parallel:       3,
		Domain:         "docs",
	})
	if err != nil {
		t.Fatalf("Index() error = %v", err)
	}
	// Six functions and their six package clause windows (Epic 59 T2).
	if result.ChunksCreated != 12 {
		t.Errorf("ChunksCreated = %d, want 12", result.ChunksCreated)
	}

	stored, err := storage.List(ctx, ListOptions{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(stored) != 12 {
		t.Fatalf("storage holds %d chunks, want 12 - a parallel sub-batch was dropped or duplicated", len(stored))
	}
	for _, c := range stored {
		if c.Domain != "docs" {
			t.Errorf("chunk %s Domain = %q, want \"docs\" from IndexOptions", c.ID, c.Domain)
		}
	}
}

// TestIndexManager_CrossFileBatching_SkipsUnchunkableFiles pins that a file the chunker
// rejects is recorded as skipped with an error message rather than aborting the batch.
func TestIndexManager_CrossFileBatching_SkipsUnchunkableFiles(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "good.go"), goSource("Good"), 0644); err != nil {
		t.Fatalf("failed to write good.go: %v", err)
	}
	// Valid extension, unparseable content.
	if err := os.WriteFile(filepath.Join(tmpDir, "bad.go"), []byte("this is not go at all {{{"), 0644); err != nil {
		t.Fatalf("failed to write bad.go: %v", err)
	}

	storage := newFileStorage(t)
	mgr := NewIndexManager(storage, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())

	result, err := mgr.Index(context.Background(), tmpDir, IndexOptions{EmbedBatchSize: 4})
	if err != nil {
		t.Fatalf("Index() error = %v", err)
	}
	if result.FilesSkipped != 1 {
		t.Errorf("FilesSkipped = %d, want 1", result.FilesSkipped)
	}
	if len(result.Errors) != 1 || !strings.Contains(result.Errors[0], "bad.go") {
		t.Errorf("Errors = %v, want one entry naming bad.go", result.Errors)
	}
	if result.FilesProcessed != 1 {
		t.Errorf("FilesProcessed = %d, want 1 (good.go still indexed)", result.FilesProcessed)
	}
}

// countingChunker is a real chunker that counts the Chunk calls made for each path.
type countingChunker struct {
	Chunker
	calls map[string]int
}

func (c *countingChunker) Chunk(path string, content []byte) ([]Chunk, error) {
	c.calls[path]++
	return c.Chunker.Chunk(path, content)
}

// batchOrderingEmbedder records whether the first file of batch 2 had already
// been chunked when the first embedding request arrived.
type batchOrderingEmbedder struct {
	trackingEmbedder
	chunker                           *countingChunker
	secondBatchFile                   string
	secondBatchChunkCallsAtFirstEmbed int
}

func (e *batchOrderingEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if e.CallCount() == 0 {
		e.secondBatchChunkCallsAtFirstEmbed = e.chunker.calls[e.secondBatchFile]
	}
	return e.trackingEmbedder.EmbedBatch(ctx, texts)
}

// TestIndexManager_CrossFileBatching_FlushesBeforeChunkingNextBatch defends the
// memory bound of the batched index. Building every batch before the first embed
// retains every file's content; the first batch must be completely flushed before
// the chunker sees a file from batch 2. Building all batches first turns this red.
func TestIndexManager_CrossFileBatching_FlushesBeforeChunkingNextBatch(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.go", "b.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), goSource(strings.ToUpper(name[:1])), 0644); err != nil {
			t.Fatal(err)
		}
	}

	chunker := &countingChunker{Chunker: NewGoChunker(), calls: map[string]int{}}
	factory := NewChunkerFactory()
	factory.Register("go", chunker)
	secondBatchFile := filepath.Join(dir, "b.go")
	embedder := &batchOrderingEmbedder{
		trackingEmbedder: trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}},
		chunker:          chunker,
		secondBatchFile:  secondBatchFile,
	}
	mgr := NewIndexManager(newFileStorage(t), embedder, factory)

	var uploads []UploadProgressEvent
	result, err := mgr.Index(context.Background(), dir, IndexOptions{
		EmbedBatchSize: 2,
		OnUploadProgress: func(event UploadProgressEvent) {
			uploads = append(uploads, event)
		},
	})
	if err != nil {
		t.Fatalf("Index() error = %v", err)
	}
	if result.FilesProcessed != 2 || result.ChunksCreated != 4 {
		t.Fatalf("Index() processed %d files and created %d chunks, want 2 and 4", result.FilesProcessed, result.ChunksCreated)
	}
	if chunker.calls[secondBatchFile] != 1 {
		t.Fatalf("chunker saw batch-2 file %d times, want 1", chunker.calls[secondBatchFile])
	}
	if embedder.secondBatchChunkCallsAtFirstEmbed != 0 {
		t.Errorf("first EmbedBatch happened after the chunker saw a batch-2 file; want the first batch flushed before chunking batch 2")
	}
	if len(uploads) != 2 {
		t.Fatalf("OnUploadProgress fired %d times, want once for each of 2 batches", len(uploads))
	}
	if uploads[0].Total != 0 {
		t.Errorf("first streaming upload Total = %d, want 0 while later batches are unknown", uploads[0].Total)
	}
	for _, event := range uploads {
		if event.ETASeconds != 0 {
			t.Errorf("streaming upload ETA = %f, want 0 while no remaining batch count is known", event.ETASeconds)
		}
	}
}

// assertStoredHash fails unless the file_hashes row of file holds its content's hash.
func assertStoredHash(t *testing.T, storage *SQLiteStorage, file string) {
	t.Helper()
	content, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if hash, err := storage.GetFileHash(context.Background(), file); err != nil || hash != hashContent(string(content)) {
		t.Errorf("%s stored hash = %q (err %v), want its content's", filepath.Base(file), hash, err)
	}
}

// TestIndexManager_CrossFileBatching_CommitsZeroChunkTail defends the hash of a file
// that yields no chunks. The last batch was kept only if it held chunks, so an empty file
// after the last full batch, or a tree of nothing but empty files, lost its hash: no error
// named it, and every later update chunked it again.
func TestIndexManager_CrossFileBatching_CommitsZeroChunkTail(t *testing.T) {
	for _, tc := range []struct {
		name    string
		goFiles []string
	}{
		{"after a full batch", []string{"a.go", "b.go"}},
		{"only file in the tree", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			for _, name := range tc.goFiles {
				writeGoFile(t, dir, name, callerSource("Helper"))
			}
			empty := filepath.Join(dir, "z_empty.txt")
			if err := os.WriteFile(empty, nil, 0644); err != nil {
				t.Fatal(err)
			}

			storage := newFileStorage(t)
			embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}
			chunker := &countingChunker{Chunker: NewGenericChunker(0), calls: map[string]int{}}
			factory := goFactory()
			factory.Register("txt", chunker)
			mgr := NewIndexManager(storage, embedder, factory)

			result, err := mgr.Index(ctx, dir, IndexOptions{EmbedBatchSize: 1})
			if err != nil {
				t.Fatalf("Index() error = %v", err)
			}
			if chunker.calls[empty] != 1 {
				t.Fatalf("Index chunked z_empty.txt %d times, want 1", chunker.calls[empty])
			}
			// One batch per Go file: a batch with no chunks has nothing to embed.
			if sizes := embedder.CallSizes(); len(sizes) != len(tc.goFiles) || slices.Contains(sizes, 0) {
				t.Errorf("EmbedBatch call sizes = %v, want %d calls and none of them empty", sizes, len(tc.goFiles))
			}
			if want := len(tc.goFiles) + 1; result.FilesProcessed != want || result.FilesSkipped != 0 || len(result.Errors) != 0 {
				t.Errorf("processed %d files, skipped %d, errors %q; want %d, 0 and none", result.FilesProcessed, result.FilesSkipped, result.Errors, want)
			}
			for _, name := range tc.goFiles {
				assertStoredHash(t, storage, filepath.Join(dir, name))
			}
			assertStoredHash(t, storage, empty)

			update, err := mgr.Update(ctx, dir, UpdateOptions{})
			if err != nil {
				t.Fatalf("Update() error = %v", err)
			}
			if chunker.calls[empty] != 1 || update.FilesUpdated != 0 {
				t.Errorf("Update of an unchanged tree chunked z_empty.txt %d more times and updated %d files, want 0 and 0", chunker.calls[empty]-1, update.FilesUpdated)
			}
		})
	}
}

// TestIndexManager_CrossFileBatching_FailedHashWriteIsReported defends against a
// discarded hash write. The batched path ignored the error, so a store that cannot keep
// hashes re-embedded every file on every run while each run reported success. The file must
// be named and counted once, as skipped, and must not stop the others in its batch.
func TestIndexManager_CrossFileBatching_FailedHashWriteIsReported(t *testing.T) {
	for _, tc := range []struct {
		name           string
		embedBatchSize int
	}{
		{"one batch", 100},
		{"a batch per file", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			for _, name := range []string{"a_good.go", "b_bad.go", "c_good.go"} {
				writeGoFile(t, dir, name, callerSource("Helper"))
			}
			bad := filepath.Join(dir, "b_bad.go")

			storage := newFileStorage(t)
			if _, err := storage.db.Exec(`CREATE TRIGGER sabotage_hash_insert BEFORE INSERT ON file_hashes
				WHEN NEW.file_path LIKE '%/b_bad.go' BEGIN SELECT RAISE(ABORT, 'sabotage'); END;`); err != nil {
				t.Fatalf("create sabotage trigger: %v", err)
			}
			mgr := NewIndexManager(storage, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())

			result, err := mgr.Index(ctx, dir, IndexOptions{EmbedBatchSize: tc.embedBatchSize})
			if err != nil {
				t.Fatalf("Index() error = %v", err)
			}
			if hash, err := storage.GetFileHash(ctx, bad); err != nil || hash != "" {
				t.Fatalf("b_bad.go stored hash = %q (err %v), want none; the test needs its write to fail", hash, err)
			}
			if len(result.Errors) != 1 || !strings.HasPrefix(result.Errors[0], bad+": failed to set file hash: ") ||
				!strings.Contains(result.Errors[0], "sabotage") {
				t.Errorf("Errors = %q, want one row naming %s, the hash write and its cause", result.Errors, bad)
			}
			if result.FilesProcessed != 2 || result.FilesSkipped != 1 {
				t.Errorf("processed %d files and skipped %d, want 2 and 1", result.FilesProcessed, result.FilesSkipped)
			}
			for _, name := range []string{"a_good.go", "c_good.go"} {
				assertStoredHash(t, storage, filepath.Join(dir, name))
			}
		})
	}
}

// TestIndexManager_CrossFileBatching_ReindexesAFileWithStoredChunks defends the retry
// that a failed hash write promises when its rollback failed too. The batched path inserted a file's chunks without
// removing the ones already stored, so a file with chunks but no matching hash hit the
// UNIQUE constraint on its chunk ids and aborted the whole run. An edited file reaches
// the same insert, and a chunk or edge it no longer has must not stay behind. Each case
// must end with the chunks and edges a clean index of the same tree holds.
func TestIndexManager_CrossFileBatching_ReindexesAFileWithStoredChunks(t *testing.T) {
	storedChunkRows := func(t *testing.T, storage *SQLiteStorage) []string {
		t.Helper()
		chunks, err := storage.List(context.Background(), ListOptions{})
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		rows := make([]string, len(chunks))
		for i, c := range chunks {
			rows[i] = c.ID + " " + c.FilePath + " " + c.Name + "\n" + c.Content
		}
		slices.Sort(rows)
		return rows
	}
	sortedRefRows := func(t *testing.T, storage *SQLiteStorage) []refRow {
		t.Helper()
		rows := storedRefRows(t, storage)
		slices.SortFunc(rows, func(a, b refRow) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
		return rows
	}

	for _, tc := range []struct {
		name     string
		failHash bool
		edit     string // replaces b_bad.go before the second index, unless "unchanged"
		opts     IndexOptions
	}{
		{"hash write failed, one batch", true, "unchanged", IndexOptions{EmbedBatchSize: 100}},
		{"hash write failed, a batch per file", true, "unchanged", IndexOptions{EmbedBatchSize: 1}},
		{"hash write failed, parallel store", true, "unchanged", IndexOptions{EmbedBatchSize: 100, BatchSize: 1, Parallel: 2}},
		{"edited, same functions", false, "package sample\n\nfunc Entry() {\n\tOther()\n}\n\nfunc Extra() {}\n", IndexOptions{EmbedBatchSize: 100}},
		{"edited, a function removed", false, "package sample\n\nfunc Extra() {}\n", IndexOptions{EmbedBatchSize: 100}},
		{"edited to empty", false, "", IndexOptions{EmbedBatchSize: 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			writeGoFile(t, dir, "a_good.go", string(goSource("Helper")))
			writeGoFile(t, dir, "b_bad.go", "package sample\n\nfunc Entry() {\n\tHelper()\n}\n\nfunc Extra() {}\n")
			bad := filepath.Join(dir, "b_bad.go")
			embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}
			factory := func() *ChunkerFactory {
				f := goFactory()
				// Generic chunking gives an empty file no chunks; the Go chunker rejects it.
				if tc.edit == "" {
					f.Register("go", NewGenericChunker(0))
				}
				return f
			}

			storage := newFileStorage(t)
			if tc.failHash {
				if _, err := storage.db.Exec(`CREATE TRIGGER sabotage_hash_insert BEFORE INSERT ON file_hashes
					WHEN NEW.file_path LIKE '%/b_bad.go' BEGIN SELECT RAISE(ABORT, 'sabotage'); END;`); err != nil {
					t.Fatalf("create sabotage trigger: %v", err)
				}
				// The rollback of a failed file must fail too, or its chunks are not left stored.
				if _, err := storage.db.Exec(`CREATE TRIGGER sabotage_rollback BEFORE DELETE ON chunks
					WHEN OLD.file_path LIKE '%/b_bad.go' BEGIN SELECT RAISE(ABORT, 'sabotage'); END;`); err != nil {
					t.Fatalf("create rollback sabotage trigger: %v", err)
				}
			}
			first, err := NewIndexManager(storage, embedder, factory()).Index(ctx, dir, tc.opts)
			if err != nil {
				t.Fatalf("first Index() error = %v", err)
			}
			if tc.failHash {
				if len(first.Errors) != 1 || first.FilesSkipped != 1 {
					t.Fatalf("first index errors = %q, skipped %d; the test needs b_bad.go's hash write to fail", first.Errors, first.FilesSkipped)
				}
				if _, err := storage.db.Exec(`DROP TRIGGER sabotage_hash_insert; DROP TRIGGER sabotage_rollback`); err != nil {
					t.Fatalf("drop sabotage triggers: %v", err)
				}
			}
			if chunks, err := storage.List(ctx, ListOptions{FilePath: bad}); err != nil || len(chunks) == 0 {
				t.Fatalf("b_bad.go chunks after the first index = %d (err %v); the test needs some stored", len(chunks), err)
			}
			if tc.edit != "unchanged" {
				if err := os.WriteFile(bad, []byte(tc.edit), 0644); err != nil {
					t.Fatal(err)
				}
			}

			retry, err := NewIndexManager(storage, embedder, factory()).Index(ctx, dir, tc.opts)
			if err != nil {
				t.Fatalf("second Index() error = %v", err)
			}
			if retry.FilesProcessed != 1 || retry.FilesUnchanged != 1 || retry.FilesSkipped != 0 || len(retry.Errors) != 0 {
				t.Errorf("second index processed %d, unchanged %d, skipped %d, errors %q; want only b_bad.go processed",
					retry.FilesProcessed, retry.FilesUnchanged, retry.FilesSkipped, retry.Errors)
			}
			assertStoredHash(t, storage, bad)

			clean := newFileStorage(t)
			if _, err := NewIndexManager(clean, embedder, factory()).Index(ctx, dir, IndexOptions{}); err != nil {
				t.Fatalf("clean Index() error = %v", err)
			}
			if got, want := storedChunkRows(t, storage), storedChunkRows(t, clean); !slices.Equal(got, want) {
				t.Errorf("chunks after the second index =\n%q\nwant a clean index's\n%q", got, want)
			}
			if got, want := sortedRefRows(t, storage), sortedRefRows(t, clean); !slices.Equal(got, want) {
				t.Errorf("refs after the second index =\n%+v\nwant a clean index's\n%+v", got, want)
			}
		})
	}
}

// TestIndexManager_CrossFileBatching_KeepsOldChunksOnFailure defends what is already
// stored for an edited file when its batch cannot be replaced: a failed embed must come
// before the old chunks are removed, and a failed removal must be returned as the cause
// rather than surface as a duplicate-id insert.
func TestIndexManager_CrossFileBatching_KeepsOldChunksOnFailure(t *testing.T) {
	embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}
	for _, tc := range []struct {
		name string
		// second builds the manager whose index of the edited file fails.
		second func(inner Storage) *IndexManager
		want   string
	}{
		{"embed fails", func(inner Storage) *IndexManager {
			return NewIndexManager(inner, &failingEmbedder{trackingEmbedder: trackingEmbedder{embedding: embedder.embedding}, marker: "After"}, goFactory())
		}, "failed to generate embeddings"},
		{"delete fails", func(inner Storage) *IndexManager {
			return NewIndexManager(&deleteErrStorage{Storage: inner, err: errFault}, embedder, goFactory())
		}, "a.go: failed to remove old chunks (batch 1): injected fault"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			writeGoFile(t, dir, "a.go", string(goSource("Before")))
			file := filepath.Join(dir, "a.go")
			inner := newFileStorage(t)
			opts := IndexOptions{EmbedBatchSize: 100}
			if _, err := NewIndexManager(inner, embedder, goFactory()).Index(ctx, dir, opts); err != nil {
				t.Fatalf("first Index() error = %v", err)
			}
			before, err := inner.List(ctx, ListOptions{FilePath: file})
			if err != nil || len(before) == 0 {
				t.Fatalf("chunks after the first index = %d (err %v), want some", len(before), err)
			}

			writeGoFile(t, dir, "a.go", string(goSource("After")))
			if _, err := tc.second(inner).Index(ctx, dir, opts); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("second Index() error = %v, want it to contain %q", err, tc.want)
			}
			after, err := inner.List(ctx, ListOptions{FilePath: file})
			if err != nil || !slices.Equal(after, before) {
				t.Errorf("chunks after the failed index = %+v (err %v), want the old ones", after, err)
			}
		})
	}
}

// TestIndexManager_CrossFileBatching_ResumesAnAbortedFirstIndex defends resuming a first
// index that stopped part way. Its committed batches were stored with no chunking version
// recorded, so the next index refused them as a legacy index and demanded --force. The
// aborted index must also never read as fresh, and only a complete run clears the marker.
func TestIndexManager_CrossFileBatching_ResumesAnAbortedFirstIndex(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	gitRun(t, repo, "init")
	commitGoFile(t, repo, "a.go", "Good")
	commitGoFile(t, repo, "b.go", "Broken")
	storage := newFileStorage(t)
	embedder := &failingEmbedder{trackingEmbedder: trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, marker: "Broken"}
	mgr := NewIndexManager(storage, embedder, goFactory())

	if _, err := mgr.Index(ctx, repo, IndexOptions{EmbedBatchSize: 1}); err == nil {
		t.Fatal("first Index() error = nil; the test needs b.go's batch to abort the run")
	}
	assertStoredHash(t, storage, filepath.Join(repo, "a.go"))
	if s := CheckStaleness(ctx, storage, repo); s.State != StalenessUnknown || s.Reason != StalenessReasonIncompleteRebuild {
		t.Errorf("staleness after the aborted index = %s/%s, want %s/%s", s.State, s.Reason, StalenessUnknown, StalenessReasonIncompleteRebuild)
	}

	embedder.marker = "\x00never"
	resumed, err := mgr.Index(ctx, repo, IndexOptions{EmbedBatchSize: 1})
	if err != nil {
		t.Fatalf("resumed Index() error = %v", err)
	}
	if resumed.FilesProcessed != 1 || resumed.FilesUnchanged != 1 || len(resumed.Errors) != 0 {
		t.Errorf("resumed index processed %d, unchanged %d, errors %q; want 1, 1 and none", resumed.FilesProcessed, resumed.FilesUnchanged, resumed.Errors)
	}
	assertStoredHash(t, storage, filepath.Join(repo, "b.go"))
	if got := mustLastIndex(t, storage); got.Incomplete || got.Commit != gitHead(t, repo) {
		t.Errorf("record after the resumed index = %+v, want complete at HEAD", *got)
	}
}

// refRow is one stored edge named by its source chunk and, once resolved, its target
// chunk, so two indexes of the same tree compare without depending on chunk ids.
type refRow struct {
	Source, Type, Name, Target string
}

// storedRefRows reads every edge in the refs table, in the order they were stored.
func storedRefRows(t *testing.T, storage *SQLiteStorage) []refRow {
	t.Helper()
	rows, err := storage.db.QueryContext(context.Background(), `
		SELECT source.name, r.ref_type, r.ref_name, COALESCE(target.name, '')
		FROM chunk_refs r
		JOIN chunks source ON source.id = r.chunk_id
		LEFT JOIN chunks target ON target.id = r.ref_target_id
		ORDER BY r.id`)
	if err != nil {
		t.Fatalf("query refs: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var got []refRow
	for rows.Next() {
		var r refRow
		if err := rows.Scan(&r.Source, &r.Type, &r.Name, &r.Target); err != nil {
			t.Fatalf("scan ref: %v", err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read refs: %v", err)
	}
	return got
}

// TestIndexManager_CrossFileBatching_StoresSameRefs defends the call graph of a batched
// index. indexWithCrossFileBatching stored chunks and file hashes but never extracted
// references, so `index --embed-batch-size N` exited 0 with an empty refs table, and
// callers and refs then answered "none" for code that does have callers. Sizes 1 and 2
// flush a batch per file, and each file calls into the other, so edges cross the batch
// boundary both ways; 8 holds the whole tree in one batch. The rows are compared in stored
// order, so a batch whose edges are lost, repeated or stored out of turn shows.
func TestIndexManager_CrossFileBatching_StoresSameRefs(t *testing.T) {
	tmpDir := t.TempDir()
	writeGoFile(t, tmpDir, "helper.go", `package sample

func Helper(n int) int {
	return n + 1
}

func Twice() int {
	return Second() * 2
}
`)
	writeGoFile(t, tmpDir, "entry.go", `package sample

import "fmt"

func Entry() {
	fmt.Println(Helper(1))
}

func Second() int {
	return Helper(2)
}
`)

	indexRefs := func(t *testing.T, embedBatchSize int) ([]refRow, int) {
		t.Helper()
		storage := newFileStorage(t)
		embedder := &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}
		mgr := NewIndexManager(storage, embedder, goFactory())
		result, err := mgr.Index(context.Background(), tmpDir, IndexOptions{EmbedBatchSize: embedBatchSize})
		if err != nil {
			t.Fatalf("Index(EmbedBatchSize: %d) error = %v", embedBatchSize, err)
		}
		if result.FilesProcessed != 2 {
			t.Fatalf("Index(EmbedBatchSize: %d) FilesProcessed = %d, want 2", embedBatchSize, result.FilesProcessed)
		}
		return storedRefRows(t, storage), embedder.CallCount()
	}

	perFile, _ := indexRefs(t, 0)

	// The cross-file call must be in the per-file index, or the comparison proves nothing.
	crossFileCall := refRow{"Entry", "calls", "Helper", "Helper"}
	if !slices.Contains(perFile, crossFileCall) {
		t.Fatalf("per-file index refs = %+v, want them to include %+v", perFile, crossFileCall)
	}

	for _, tc := range []struct{ embedBatchSize, batches int }{{1, 2}, {2, 2}, {8, 1}} {
		t.Run(fmt.Sprintf("EmbedBatchSize %d", tc.embedBatchSize), func(t *testing.T) {
			batched, batches := indexRefs(t, tc.embedBatchSize)
			if batches != tc.batches {
				t.Fatalf("flushed %d batches, want %d", batches, tc.batches)
			}
			if !slices.ContainsFunc(batched, func(r refRow) bool { return r.Type == "calls" }) {
				t.Errorf("batched index holds no calls row (%d refs in total)", len(batched))
			}
			if !slices.Equal(batched, perFile) {
				t.Errorf("batched index refs =\n%+v\nwant the per-file index's\n%+v", batched, perFile)
			}
		})
	}
}

// gitRun runs a git command in dir with a deterministic identity.
func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@test.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@test.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

// TestIndexManager_UpdateGit pins the git-aware incremental update: only files git
// reports as changed are re-indexed, files git reports as deleted have their chunks
// removed, and untouched files are left alone.
func TestIndexManager_UpdateGit(t *testing.T) {
	tmpDir := t.TempDir()
	gitRun(t, tmpDir, "init")

	write := func(name string, fn string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(tmpDir, name), goSource(fn), 0644); err != nil {
			t.Fatalf("failed to write %s: %v", name, err)
		}
	}
	write("keep.go", "Keep")
	write("change.go", "Change")
	write("drop.go", "Drop")
	gitRun(t, tmpDir, "add", ".")
	gitRun(t, tmpDir, "commit", "-m", "initial")

	storage := newFileStorage(t)
	mgr := NewIndexManager(storage, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())
	ctx := context.Background()

	if _, err := mgr.Index(ctx, tmpDir, IndexOptions{}); err != nil {
		t.Fatalf("Index() error = %v", err)
	}
	before, err := storage.List(ctx, ListOptions{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	// One function and one package clause window per file (Epic 59 T2).
	if len(before) != 6 {
		t.Fatalf("initial index stored %d chunks, want 6", len(before))
	}

	// One modified file, one deleted file, one new file; keep.go is untouched.
	write("change.go", "ChangeRenamed")
	if err := os.Remove(filepath.Join(tmpDir, "drop.go")); err != nil {
		t.Fatalf("failed to remove drop.go: %v", err)
	}
	write("added.go", "Added")
	gitRun(t, tmpDir, "add", "-A")
	gitRun(t, tmpDir, "commit", "-m", "second")

	result, err := mgr.UpdateGit(ctx, tmpDir, "HEAD~1", UpdateOptions{})
	if err != nil {
		t.Fatalf("UpdateGit() error = %v", err)
	}

	if result.FilesUpdated != 2 {
		t.Errorf("FilesUpdated = %d, want 2 (change.go and added.go)", result.FilesUpdated)
	}
	if result.FilesRemoved != 1 {
		t.Errorf("FilesRemoved = %d, want 1 (drop.go)", result.FilesRemoved)
	}
	if result.ChunksCreated != 4 {
		t.Errorf("ChunksCreated = %d, want 4 (a function and a package window in each of two files)", result.ChunksCreated)
	}

	after, err := storage.List(ctx, ListOptions{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	names := map[string]bool{}
	for _, c := range after {
		names[c.Name] = true
	}
	if !names["ChangeRenamed"] {
		t.Error("the modified file was not re-indexed under its new function name")
	}
	if names["Change"] {
		t.Error("the stale chunk from change.go was not removed")
	}
	if names["Drop"] {
		t.Error("chunks from the deleted file were not removed")
	}
	if !names["Keep"] || !names["Added"] {
		t.Errorf("indexed names = %v, want Keep and Added present", names)
	}
}

// TestIndexManager_UpdateGit_HonoursExcludes pins that the include/exclude filters run
// before the re-index, so an excluded file git reports as changed is left untouched.
func TestIndexManager_UpdateGit_HonoursExcludes(t *testing.T) {
	tmpDir := t.TempDir()
	gitRun(t, tmpDir, "init")

	if err := os.WriteFile(filepath.Join(tmpDir, "app.go"), goSource("App"), 0644); err != nil {
		t.Fatalf("failed to write app.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "app_test.go"), goSource("AppTest"), 0644); err != nil {
		t.Fatalf("failed to write app_test.go: %v", err)
	}
	gitRun(t, tmpDir, "add", ".")
	gitRun(t, tmpDir, "commit", "-m", "initial")

	storage := newFileStorage(t)
	mgr := NewIndexManager(storage, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())
	ctx := context.Background()

	if err := os.WriteFile(filepath.Join(tmpDir, "app.go"), goSource("AppV2"), 0644); err != nil {
		t.Fatalf("failed to rewrite app.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "app_test.go"), goSource("AppTestV2"), 0644); err != nil {
		t.Fatalf("failed to rewrite app_test.go: %v", err)
	}
	gitRun(t, tmpDir, "add", "-A")
	gitRun(t, tmpDir, "commit", "-m", "second")

	result, err := mgr.UpdateGit(ctx, tmpDir, "HEAD~1", UpdateOptions{ExcludeTests: true})
	if err != nil {
		t.Fatalf("UpdateGit() error = %v", err)
	}
	if result.FilesUpdated != 1 {
		t.Errorf("FilesUpdated = %d, want 1 (the _test.go file must be excluded)", result.FilesUpdated)
	}

	chunks, err := storage.List(ctx, ListOptions{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	for _, c := range chunks {
		if strings.HasSuffix(c.FilePath, "_test.go") {
			t.Errorf("an excluded test file was indexed: %s", c.FilePath)
		}
	}
	if chunks = goDeclChunks(chunks); len(chunks) != 1 || chunks[0].Name != "AppV2" {
		t.Errorf("indexed declaration chunks = %v, want only AppV2", chunks)
	}
}

// TestIndexManager_UpdateGit_NotARepo pins that a non-repository path fails with a
// wrapped git error instead of silently reporting an empty update.
func TestIndexManager_UpdateGit_NotARepo(t *testing.T) {
	storage := newFileStorage(t)
	mgr := NewIndexManager(storage, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())

	_, err := mgr.UpdateGit(context.Background(), t.TempDir(), "HEAD~1", UpdateOptions{})
	if err == nil {
		t.Fatal("UpdateGit() on a non-repository should fail")
	}
	if !strings.Contains(err.Error(), "failed to get git changes") {
		t.Errorf("error = %v, want it wrapped as a git-changes failure", err)
	}
}

// TestIndexManager_FileMatchesFilters pins the single-file filter used by UpdateGit:
// excludes win over includes, a bare directory name excludes any file beneath it, a
// doublestar pattern matches on the relative path, and an unknown extension is rejected
// because no chunker can handle it.
func TestIndexManager_FileMatchesFilters(t *testing.T) {
	mgr := NewIndexManager(newFileStorage(t), &trackingEmbedder{embedding: []float32{0, 0, 0, 0}}, goFactory())
	root := "/repo"

	tests := []struct {
		name         string
		abs          string
		includes     []string
		excludes     []string
		excludeTests bool
		want         bool
	}{
		{"plain go file", "/repo/pkg/app.go", nil, nil, false, true},
		{"unknown extension", "/repo/README.md", nil, nil, false, false},
		{"excluded by bare directory name", "/repo/vendor/lib.go", nil, []string{"vendor"}, false, false},
		{"excluded by glob on basename", "/repo/pkg/app.go", nil, []string{"app.*"}, false, false},
		{"excluded by doublestar path", "/repo/internal/gen/api.go", nil, []string{"**/gen/**"}, false, false},
		{"test file excluded by ExcludeTests", "/repo/pkg/app_test.go", nil, nil, true, false},
		{"test file kept without ExcludeTests", "/repo/pkg/app_test.go", nil, nil, false, true},
		{"include glob matches", "/repo/pkg/app.go", []string{"*.go"}, nil, false, true},
		{"include glob does not match", "/repo/pkg/app.go", []string{"*.py"}, nil, false, false},
		{"include doublestar matches path", "/repo/pkg/deep/app.go", []string{"pkg/**/*.go"}, nil, false, true},
		{"exclude beats include", "/repo/pkg/app.go", []string{"*.go"}, []string{"*.go"}, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mgr.fileMatchesFilters(root, tt.abs, tt.includes, tt.excludes, tt.excludeTests)
			if got != tt.want {
				t.Errorf("fileMatchesFilters(%s) = %v, want %v", tt.abs, got, tt.want)
			}
		})
	}
}

// TestIndexManager_CollectFiles pins the directory walk: it returns only files a chunker
// can handle and honours bare-name, glob, doublestar and ExcludeTests exclusions.
func TestIndexManager_CollectFiles(t *testing.T) {
	tmpDir := t.TempDir()
	files := []string{
		"app.go",
		"app_test.go",
		"README.md",
		filepath.Join("vendor", "lib.go"),
		filepath.Join("internal", "deep", "util.go"),
		filepath.Join("testdata", "fixture.go"),
	}
	for _, f := range files {
		full := filepath.Join(tmpDir, f)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatalf("failed to create dir for %s: %v", f, err)
		}
		if err := os.WriteFile(full, goSource("Fn"), 0644); err != nil {
			t.Fatalf("failed to write %s: %v", f, err)
		}
	}

	mgr := NewIndexManager(newFileStorage(t), &trackingEmbedder{embedding: []float32{0, 0, 0, 0}}, goFactory())

	rel := func(collected []string) []string {
		out := make([]string, len(collected))
		for i, c := range collected {
			r, err := filepath.Rel(tmpDir, c)
			if err != nil {
				t.Fatalf("Rel() error = %v", err)
			}
			out[i] = filepath.ToSlash(r)
		}
		sort.Strings(out)
		return out
	}

	all, _, err := mgr.collectFiles(tmpDir, nil, nil, false)
	if err != nil {
		t.Fatalf("collectFiles() error = %v", err)
	}
	got := rel(all)
	want := []string{"app.go", "app_test.go", "internal/deep/util.go", "testdata/fixture.go", "vendor/lib.go"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("collectFiles() = %v, want %v (README.md has no chunker)", got, want)
	}

	filtered, _, err := mgr.collectFiles(tmpDir, nil, []string{"vendor"}, true)
	if err != nil {
		t.Fatalf("collectFiles() error = %v", err)
	}
	got = rel(filtered)
	want = []string{"app.go", "internal/deep/util.go"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("collectFiles(exclude vendor, ExcludeTests) = %v, want %v", got, want)
	}

	deep, _, err := mgr.collectFiles(tmpDir, nil, []string{"**/deep/**"}, false)
	if err != nil {
		t.Fatalf("collectFiles() error = %v", err)
	}
	for _, f := range rel(deep) {
		if strings.Contains(f, "deep/") {
			t.Errorf("doublestar exclude did not drop %s", f)
		}
	}

	only, _, err := mgr.collectFiles(tmpDir, []string{"util.go"}, nil, false)
	if err != nil {
		t.Fatalf("collectFiles() error = %v", err)
	}
	got = rel(only)
	if len(got) != 1 || got[0] != "internal/deep/util.go" {
		t.Errorf("collectFiles(include util.go) = %v, want just internal/deep/util.go", got)
	}
}

// TestIndexManager_UnreadableFileReportsProgress defends against an unreadable file
// stalling the progress display: the count it reports skips that file's number, so a
// run whose last file is unreadable never reaches Total. Both the per-file and the
// batched path must report the file as Skipped.
func TestIndexManager_UnreadableFileReportsProgress(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read a file with no permissions")
	}
	dir := t.TempDir()
	for _, name := range []string{"one.go", "two.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), goSource(strings.ToUpper(name[:1])+name[1:3]), 0644); err != nil {
			t.Fatal(err)
		}
	}
	unreadable := filepath.Join(dir, "two.go")
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0644) })

	for _, path := range []struct {
		name string
		opts IndexOptions
	}{
		{"per-file", IndexOptions{}},
		{"batched", IndexOptions{EmbedBatchSize: 100}},
	} {
		t.Run(path.name, func(t *testing.T) {
			var events []ProgressEvent
			opts := path.opts
			opts.OnProgress = func(e ProgressEvent) { events = append(events, e) }

			mgr := NewIndexManager(newFileStorage(t), &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())
			result, err := mgr.Index(context.Background(), dir, opts)
			if err != nil {
				t.Fatalf("Index() error = %v", err)
			}
			if result.FilesSkipped != 1 {
				t.Fatalf("FilesSkipped = %d, want 1; the test needs two.go to be unreadable", result.FilesSkipped)
			}

			var got *ProgressEvent
			for i := range events {
				if events[i].FilePath == unreadable {
					got = &events[i]
				}
			}
			if got == nil {
				t.Fatalf("no progress event for the unreadable file; events = %+v", events)
			}
			if !got.Skipped || got.Total != 2 {
				t.Errorf("unreadable file event = %+v, want Skipped with Total 2", *got)
			}
		})
	}
}

// hashErrStorage wraps a real storage whose GetFileHash always fails.
type hashErrStorage struct {
	Storage
	err error
}

func (s *hashErrStorage) GetFileHash(ctx context.Context, filePath string) (string, error) {
	return "", s.err
}

// TestIndexManager_FileHashReadFailureCountsAsFailed defends against a store that cannot
// say whether a file is indexed being read as "needs indexing": the file was re-indexed
// and counted processed, so the store failure vanished. It must be counted as failed and
// named, on both Index paths and both Update paths, and not re-indexed by a full-scan
// Update either.
func TestIndexManager_FileHashReadFailureCountsAsFailed(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "one.go")
	if err := os.WriteFile(file, goSource("One"), 0644); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("hash lookup failed")

	newMgr := func(t *testing.T) (*IndexManager, *SQLiteStorage) {
		inner := newFileStorage(t)
		return NewIndexManager(&hashErrStorage{Storage: inner, err: boom}, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory()), inner
	}
	assertNotIndexed := func(t *testing.T, inner *SQLiteStorage) {
		t.Helper()
		indexed, err := inner.ListIndexedFiles(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if indexed[file] {
			t.Errorf("%s was indexed although its stored hash could not be read", file)
		}
	}

	for _, path := range []struct {
		name string
		opts IndexOptions
	}{
		{"per-file", IndexOptions{}},
		{"batched", IndexOptions{EmbedBatchSize: 100}},
	} {
		t.Run(path.name, func(t *testing.T) {
			mgr, inner := newMgr(t)
			result, err := mgr.Index(context.Background(), dir, path.opts)
			if err != nil {
				t.Fatalf("Index() error = %v", err)
			}
			if result.FilesProcessed != 0 || result.FilesSkipped != 1 {
				t.Errorf("FilesProcessed = %d, FilesSkipped = %d; want 0 and 1", result.FilesProcessed, result.FilesSkipped)
			}
			if len(result.Errors) != 1 || !strings.Contains(result.Errors[0], file) || !strings.Contains(result.Errors[0], boom.Error()) {
				t.Errorf("Errors = %q, want one naming %s and the store failure", result.Errors, file)
			}
			assertNotIndexed(t, inner)
		})
	}

	t.Run("full-scan update", func(t *testing.T) {
		mgr, inner := newMgr(t)
		result, err := mgr.Update(context.Background(), dir, UpdateOptions{Domain: "code"})
		if err != nil {
			t.Fatalf("Update() error = %v", err)
		}
		if result.FilesUpdated != 0 || result.FilesSkipped != 1 {
			t.Errorf("FilesUpdated = %d, FilesSkipped = %d; want 0 and 1", result.FilesUpdated, result.FilesSkipped)
		}
		if len(result.Errors) != 1 || !strings.Contains(result.Errors[0], file) || !strings.Contains(result.Errors[0], boom.Error()) {
			t.Errorf("Errors = %q, want one naming %s and the store failure", result.Errors, file)
		}
		assertNotIndexed(t, inner)
	})

	t.Run("git update", func(t *testing.T) {
		repo := t.TempDir()
		gitRun(t, repo, "init")
		commitGoFile(t, repo, "base.go", "Base")
		commitGoFile(t, repo, "changed.go", "Changed")
		changed := filepath.Join(repo, "changed.go")

		inner := newFileStorage(t)
		mgr := NewIndexManager(&hashErrStorage{Storage: inner, err: boom}, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())
		result, err := mgr.UpdateGit(context.Background(), repo, "HEAD~1", UpdateOptions{Domain: "code"})
		if err != nil {
			t.Fatalf("UpdateGit() error = %v", err)
		}
		if result.FilesUpdated != 0 || result.FilesSkipped != 1 {
			t.Errorf("FilesUpdated = %d, FilesSkipped = %d; want 0 and 1", result.FilesUpdated, result.FilesSkipped)
		}
		if len(result.Errors) != 1 || !strings.Contains(result.Errors[0], changed) || !strings.Contains(result.Errors[0], boom.Error()) {
			t.Errorf("Errors = %q, want one naming %s and the store failure", result.Errors, changed)
		}
	})
}

// TestIndexManager_LastIndexWriteFailureMessage defends against Index's error claiming
// "index updated" when it is returned: the caller reads that as success with a footnote.
func TestIndexManager_LastIndexWriteFailureMessage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "one.go"), goSource("One"), 0644); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("disk full")
	storage := &lastIndexStorage{Storage: newFileStorage(t), setErr: boom}
	mgr := NewIndexManager(storage, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())

	_, err := mgr.Index(context.Background(), dir, IndexOptions{})
	if !errors.Is(err, boom) {
		t.Fatalf("Index() error = %v, want the SetLastIndex failure", err)
	}
	if strings.HasPrefix(err.Error(), "index updated") {
		t.Errorf("Index() error = %q, must not begin \"index updated\"", err)
	}
}

// TestIndexManager_UpdateGitUnresolvableRefLeavesLastIndex defends the guard on a ref
// that git diff accepts but that names no commit (a tree). Its resolved commit is empty,
// which matches the empty commit an index made before the first commit records, so
// without the guard the update would claim the index is at HEAD when the changes before
// that tree were never applied.
func TestIndexManager_UpdateGitUnresolvableRefLeavesLastIndex(t *testing.T) {
	repo := t.TempDir()
	gitRun(t, repo, "init")
	commitGoFile(t, repo, "one.go", "One")
	commitGoFile(t, repo, "two.go", "Two")
	ctx := context.Background()

	storage := newFileStorage(t)
	mgr := NewIndexManager(storage, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())
	planted := LastIndex{ChunkingVersion: CurrentChunkingVersion, Commit: "", IndexedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	if err := storage.SetLastIndex(ctx, planted); err != nil {
		t.Fatal(err)
	}

	result, err := mgr.UpdateGit(ctx, repo, "HEAD~1^{tree}", UpdateOptions{Domain: "code"})
	if err != nil {
		t.Fatalf("UpdateGit() error = %v", err)
	}
	if result.FilesUpdated != 1 {
		t.Fatalf("FilesUpdated = %d, want 1; the test needs git diff to accept the tree ref", result.FilesUpdated)
	}
	if got := mustLastIndex(t, storage); got.Commit != planted.Commit || !got.IndexedAt.Equal(planted.IndexedAt) {
		t.Errorf("after an update from a tree ref: got %+v, want unchanged %+v", *got, planted)
	}
}

// TestIndexManager_UpdateGit_CountsAndNamesAFailedFile is the git-path twin of
// TestIndexManager_Update_CountsAndNamesAFailedFile: a changed file whose embed fails
// was dropped silently, and on this path its old chunks are already deleted.
func TestIndexManager_UpdateGit_CountsAndNamesAFailedFile(t *testing.T) {
	repo := t.TempDir()
	gitRun(t, repo, "init")
	commitGoFile(t, repo, "base.go", "Base")
	commitGoFile(t, repo, "good.go", "Good")
	commitGoFile(t, repo, "bad.go", "Poisoned")

	storage := newFileStorage(t)
	embedder := &poisonEmbedder{trackingEmbedder: trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, marker: "Poisoned"}
	mgr := NewIndexManager(storage, embedder, goFactory())

	result, err := mgr.UpdateGit(context.Background(), repo, "HEAD~2", UpdateOptions{Domain: "code"})
	if err != nil {
		t.Fatalf("UpdateGit() error = %v", err)
	}

	assertOneFailedFile(t, storage, result, filepath.Join(repo, "good.go"), filepath.Join(repo, "bad.go"))
}
