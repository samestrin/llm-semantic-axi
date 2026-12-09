package semantic

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fallbackStub stands in for treesitter.Fallback, which this package cannot
// import: content containing "BROKEN" is reported as a parse failure, "BUDGET"
// as a parse-budget exhaustion, and "PANIC" as a chunker failure.
type fallbackStub struct{}

func (fallbackStub) SupportedExtensions() []string { return []string{"fb"} }

func (s fallbackStub) Chunk(path string, content []byte) ([]Chunk, error) {
	chunks, _, err := s.ChunkWithFallback(path, content)
	return chunks, err
}

func (fallbackStub) ChunkWithFallback(path string, content []byte) ([]Chunk, FallbackReason, error) {
	c := Chunk{FilePath: path, Type: ChunkFile, Name: filepath.Base(path), Content: string(content), StartLine: 1, EndLine: 1, Language: "fb"}
	c.ID = c.GenerateID()
	switch {
	case strings.Contains(string(content), "PANIC"):
		return []Chunk{c}, FallbackChunkerFailed, nil
	case strings.Contains(string(content), "BUDGET"):
		return []Chunk{c}, FallbackParseBudget, nil
	case strings.Contains(string(content), "BROKEN"):
		return []Chunk{c}, FallbackParseFailed, nil
	}
	return []Chunk{c}, FallbackNone, nil
}

func fallbackFixture(t *testing.T, files map[string]string) (string, *IndexManager) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	factory := NewChunkerFactory()
	factory.Register("fb", fallbackStub{})
	mgr := NewIndexManager(newFileStorage(t), &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, factory)
	return dir, mgr
}

// Defends AC2 through both index paths: a fallen-back file must be counted
// and named in the result, or the output has nothing to state. The cross-file
// batching path chunks through a different function from the per-file path,
// so each needs its own check.
func TestIndex_CountsFilesThatFellBack(t *testing.T) {
	for name, opts := range map[string]IndexOptions{
		"per-file":   {},
		"cross-file": {EmbedBatchSize: 10},
	} {
		t.Run(name, func(t *testing.T) {
			dir, mgr := fallbackFixture(t, map[string]string{"good.fb": "fine", "bad.fb": "BROKEN"})

			result, err := mgr.Index(context.Background(), dir, opts)
			if err != nil {
				t.Fatalf("Index: %v", err)
			}
			if result.FilesFallback != 1 {
				t.Errorf("FilesFallback = %d, want 1", result.FilesFallback)
			}
			want := filepath.Join(dir, "bad.fb")
			if len(result.FallbackFiles) != 1 || result.FallbackFiles[0] != want {
				t.Errorf("FallbackFiles = %v, want [%s]", result.FallbackFiles, want)
			}
			if result.FilesProcessed != 2 {
				t.Errorf("FilesProcessed = %d, want 2: a fallen-back file is still indexed", result.FilesProcessed)
			}
		})
	}
}

// Defends "a clean fixture reports none": a count that is non-zero for clean
// files would be noise nobody reads.
func TestIndex_CleanFixtureCountsNoFallback(t *testing.T) {
	dir, mgr := fallbackFixture(t, map[string]string{"good.fb": "fine"})

	result, err := mgr.Index(context.Background(), dir, IndexOptions{})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if result.FilesFallback != 0 || len(result.FallbackFiles) != 0 {
		t.Errorf("clean fixture reported fallback: %d %v", result.FilesFallback, result.FallbackFiles)
	}
}

// Defends the full-scan index-update path: an edit that breaks a file's
// syntax must be counted there too, not only on a full index, and the reason
// must survive the diff path — a chunker failure is not a parse failure here
// either.
func TestUpdate_CountsFilesThatFellBack(t *testing.T) {
	dir, mgr := fallbackFixture(t, map[string]string{
		"good.fb":    "fine",
		"bad.fb":     "fine too",
		"budget.fb":  "within budget",
		"chunker.fb": "fine as well",
	})
	ctx := context.Background()
	if _, err := mgr.Index(ctx, dir, IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.fb"), []byte("now BROKEN"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "budget.fb"), []byte("now BUDGET"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "chunker.fb"), []byte("now PANIC"), 0644); err != nil {
		t.Fatal(err)
	}

	result, err := mgr.Update(ctx, dir, UpdateOptions{})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if result.FilesFallback != 3 {
		t.Errorf("FilesFallback = %d, want 3", result.FilesFallback)
	}
	wantBudget := filepath.Join(dir, "budget.fb")
	if len(result.FallbackParseBudgetFiles) != 1 || result.FallbackParseBudgetFiles[0] != wantBudget {
		t.Errorf("FallbackParseBudgetFiles = %v, want [%s]", result.FallbackParseBudgetFiles, wantBudget)
	}
	wantChunker := filepath.Join(dir, "chunker.fb")
	if len(result.FallbackChunkerFailedFiles) != 1 || result.FallbackChunkerFailedFiles[0] != wantChunker {
		t.Errorf("FallbackChunkerFailedFiles = %v, want [%s]", result.FallbackChunkerFailedFiles, wantChunker)
	}
	wantParse := filepath.Join(dir, "bad.fb")
	if !containsPath(result.FallbackFiles, wantParse) {
		t.Errorf("FallbackFiles = %v, want it to name %s", result.FallbackFiles, wantParse)
	}
	if containsPath(result.FallbackChunkerFailedFiles, wantParse) {
		t.Errorf("FallbackChunkerFailedFiles = %v, want the parse failure left out", result.FallbackChunkerFailedFiles)
	}
}

// Defends the git index-update path, which chunks through processFile rather
// than the diff path the full scan uses, and rebuilds each file's fallback
// reason from the per-file IndexResult: a chunker failure must come out labelled
// as one there too, not folded into the parse failures.
func TestUpdateGit_CountsFilesThatFellBack(t *testing.T) {
	dir, mgr := fallbackFixture(t, map[string]string{
		"good.fb":    "fine",
		"bad.fb":     "fine too",
		"budget.fb":  "within budget",
		"chunker.fb": "fine as well",
	})
	gitRun(t, dir, "init")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "initial")
	ctx := context.Background()
	if _, err := mgr.Index(ctx, dir, IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.fb"), []byte("now BROKEN"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "budget.fb"), []byte("now BUDGET"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "chunker.fb"), []byte("now PANIC"), 0644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "commit", "-am", "break them")

	result, err := mgr.UpdateGit(ctx, dir, "HEAD~1", UpdateOptions{})
	if err != nil {
		t.Fatalf("UpdateGit: %v", err)
	}
	if result.FilesFallback != 3 {
		t.Errorf("FilesFallback = %d, want 3", result.FilesFallback)
	}
	wantBudget := filepath.Join(dir, "budget.fb")
	if len(result.FallbackParseBudgetFiles) != 1 || result.FallbackParseBudgetFiles[0] != wantBudget {
		t.Errorf("FallbackParseBudgetFiles = %v, want [%s]", result.FallbackParseBudgetFiles, wantBudget)
	}
	wantChunker := filepath.Join(dir, "chunker.fb")
	if len(result.FallbackChunkerFailedFiles) != 1 || result.FallbackChunkerFailedFiles[0] != wantChunker {
		t.Errorf("FallbackChunkerFailedFiles = %v, want [%s]", result.FallbackChunkerFailedFiles, wantChunker)
	}
	wantParse := filepath.Join(dir, "bad.fb")
	if !containsPath(result.FallbackFiles, wantParse) {
		t.Errorf("FallbackFiles = %v, want it to name %s", result.FallbackFiles, wantParse)
	}
	if containsPath(result.FallbackChunkerFailedFiles, wantParse) {
		t.Errorf("FallbackChunkerFailedFiles = %v, want the parse failure left out", result.FallbackChunkerFailedFiles)
	}
}

// containsPath reports whether paths names want. Used to assert on a result's
// file lists without depending on the order the scan happened to walk them.
func containsPath(paths []string, want string) bool {
	for _, p := range paths {
		if p == want {
			return true
		}
	}
	return false
}

// TestUpdate_RemovedFallbackFileLeavesNoStaleRow defends the release-gate
// sequence on the full-scan path: index a file that fell back, delete it from
// the tree, run index-update. The hash row (with its fallback reason) must go
// with the chunks, or index-status keeps listing a file that is gone and every
// later scan counts the same removal again. The kept fallback file proves the
// delete does not wipe the record of a file that is still indexed.
func TestUpdate_RemovedFallbackFileLeavesNoStaleRow(t *testing.T) {
	dir, mgr := fallbackFixture(t, map[string]string{
		"good.fb": "fine",
		"bad.fb":  "BROKEN",
		"kept.fb": "BROKEN too",
	})
	ctx := context.Background()
	if _, err := mgr.Index(ctx, dir, IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}
	badPath := filepath.Join(dir, "bad.fb")
	keptPath := filepath.Join(dir, "kept.fb")
	if err := os.Remove(badPath); err != nil {
		t.Fatalf("remove bad.fb: %v", err)
	}

	result, err := mgr.Update(ctx, dir, UpdateOptions{})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if result.FilesRemoved != 1 {
		t.Errorf("FilesRemoved = %d, want 1", result.FilesRemoved)
	}

	fallbacks, err := mgr.storage.(FallbackStore).ListFallbackFiles(ctx)
	if err != nil {
		t.Fatalf("ListFallbackFiles: %v", err)
	}
	if _, ok := fallbacks[badPath]; ok {
		t.Errorf("ListFallbackFiles still names the deleted file: %v", fallbacks)
	}
	if fallbacks[keptPath] != FallbackParseFailed {
		t.Errorf("kept fallback file reason = %q, want %q; fallbacks = %v", fallbacks[keptPath], FallbackParseFailed, fallbacks)
	}
	if hash, err := mgr.storage.GetFileHash(ctx, badPath); err != nil || hash != "" {
		t.Errorf("deleted file hash = %q, %v; want no hash row left", hash, err)
	}

	// A second scan must not count the same removal again.
	again, err := mgr.Update(ctx, dir, UpdateOptions{})
	if err != nil {
		t.Fatalf("second Update: %v", err)
	}
	if again.FilesRemoved != 0 {
		t.Errorf("second Update FilesRemoved = %d, want 0: the removal was already applied", again.FilesRemoved)
	}
}

// TestUpdateGit_DeletedFallbackFileLeavesNoStaleRow defends the same invariant
// on the git path's deleted-file loop, which reaches DeleteByFilePath through
// a different caller than the full scan.
func TestUpdateGit_DeletedFallbackFileLeavesNoStaleRow(t *testing.T) {
	dir, mgr := fallbackFixture(t, map[string]string{"good.fb": "fine", "bad.fb": "BROKEN"})
	gitRun(t, dir, "init")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "initial")
	ctx := context.Background()
	if _, err := mgr.Index(ctx, dir, IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}
	badPath := filepath.Join(dir, "bad.fb")
	gitRun(t, dir, "rm", "-q", "bad.fb")
	gitRun(t, dir, "commit", "-m", "drop bad.fb")

	result, err := mgr.UpdateGit(ctx, dir, "HEAD~1", UpdateOptions{})
	if err != nil {
		t.Fatalf("UpdateGit: %v", err)
	}
	if result.FilesRemoved != 1 {
		t.Errorf("FilesRemoved = %d, want 1", result.FilesRemoved)
	}
	fallbacks, err := mgr.storage.(FallbackStore).ListFallbackFiles(ctx)
	if err != nil {
		t.Fatalf("ListFallbackFiles: %v", err)
	}
	if _, ok := fallbacks[badPath]; ok {
		t.Errorf("ListFallbackFiles still names the deleted file: %v", fallbacks)
	}
	if hash, err := mgr.storage.GetFileHash(ctx, badPath); err != nil || hash != "" {
		t.Errorf("deleted file hash = %q, %v; want no hash row left", hash, err)
	}
}

// Defends the reason reaching the result: a chunker that errors or panics is
// windowed like a parse error is, but the summary must be able to tell the two
// apart, or the output blames the file's syntax for a broken chunker.
func TestIndex_RecordsWhyEachFileFellBack(t *testing.T) {
	dir, mgr := fallbackFixture(t, map[string]string{
		"parse.fb":   "BROKEN",
		"budget.fb":  "BUDGET",
		"chunker.fb": "PANIC",
		"good.fb":    "fine",
	})

	result, err := mgr.Index(context.Background(), dir, IndexOptions{})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if result.FilesFallback != 3 || len(result.FallbackFiles) != 3 {
		t.Fatalf("FilesFallback = %d, FallbackFiles = %v, want all three files", result.FilesFallback, result.FallbackFiles)
	}
	want := filepath.Join(dir, "chunker.fb")
	if len(result.FallbackChunkerFailedFiles) != 1 || result.FallbackChunkerFailedFiles[0] != want {
		t.Errorf("FallbackChunkerFailedFiles = %v, want [%s]", result.FallbackChunkerFailedFiles, want)
	}
	wantBudget := filepath.Join(dir, "budget.fb")
	if len(result.FallbackParseBudgetFiles) != 1 || result.FallbackParseBudgetFiles[0] != wantBudget {
		t.Errorf("FallbackParseBudgetFiles = %v, want [%s]", result.FallbackParseBudgetFiles, wantBudget)
	}
	if len(result.FallbackFiles)-len(result.FallbackChunkerFailedFiles)-len(result.FallbackParseBudgetFiles) != 1 {
		t.Errorf("parse-failure files = %v, want the one file named as neither a chunker failure nor a budget exhaustion",
			result.FallbackFiles)
	}
}

// TestCleanRunsMarshalErrorsAsAnEmptyList defends `index --json` and
// `index-update --json` on a clean run: a nil Errors marshalled as
// `"errors": null`, where a consumer reading the key as a list gets no list.
// The key stays present rather than omitted, so its absence never has to be
// read as "no errors".
func TestCleanRunsMarshalErrorsAsAnEmptyList(t *testing.T) {
	dir, mgr := fallbackFixture(t, map[string]string{"good.fb": "fine"})
	gitRun(t, dir, "init")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "initial")
	ctx := context.Background()

	assertErrorsList := func(name string, result any) {
		t.Helper()
		raw, err := json.Marshal(result)
		if err != nil {
			t.Fatalf("%s: marshal: %v", name, err)
		}
		if !strings.Contains(string(raw), `"errors":[]`) {
			t.Errorf("%s on a clean run marshals %s, want \"errors\":[]", name, raw)
		}
	}

	index, err := mgr.Index(ctx, dir, IndexOptions{})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	assertErrorsList("Index", index)

	if err := os.WriteFile(filepath.Join(dir, "good.fb"), []byte("still fine"), 0644); err != nil {
		t.Fatal(err)
	}
	update, err := mgr.Update(ctx, dir, UpdateOptions{})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if update.FilesUpdated != 1 {
		t.Fatalf("Update FilesUpdated = %d, want 1, so the run did no work", update.FilesUpdated)
	}
	assertErrorsList("Update", update)

	if err := os.WriteFile(filepath.Join(dir, "good.fb"), []byte("fine again"), 0644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "commit", "-am", "change")
	git, err := mgr.UpdateGit(ctx, dir, "HEAD~1", UpdateOptions{})
	if err != nil {
		t.Fatalf("UpdateGit: %v", err)
	}
	if git.FilesUpdated != 1 {
		t.Fatalf("UpdateGit FilesUpdated = %d, want 1, so the run did no work", git.FilesUpdated)
	}
	assertErrorsList("UpdateGit", git)
}

func writeFallbackFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
