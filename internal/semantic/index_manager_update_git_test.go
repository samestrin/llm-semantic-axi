package semantic

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// TestUpdateGit_IncompleteRecordUsesFullScan defends recovery for callers that
// use the git update directly: a partial forced rebuild has no commit to diff
// from, so every file must be scanned, the failed file retried and named, and a
// later clean run must replace the incomplete record.
func TestUpdateGit_IncompleteRecordUsesFullScan(t *testing.T) {
	repo := t.TempDir()
	gitRun(t, repo, "init")
	commitGoFile(t, repo, "one.go", "One")
	ctx := context.Background()
	storage := newFileStorage(t)
	if err := storage.SetLastIndex(ctx, LastIndex{
		ChunkingVersion: CurrentChunkingVersion,
		Root:            repo,
		Incomplete:      true,
	}); err != nil {
		t.Fatalf("SetLastIndex: %v", err)
	}
	embedder := &failingEmbedder{trackingEmbedder: trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, marker: "One"}
	mgr := NewIndexManager(storage, embedder, goFactory())

	result, err := mgr.UpdateGit(ctx, repo, "HEAD", UpdateOptions{Domain: "code"})
	if err != nil {
		t.Fatalf("UpdateGit with an incomplete current record: %v", err)
	}
	if result.Mode != "full" {
		t.Errorf("Mode = %q, want full while the record is incomplete", result.Mode)
	}
	path := filepath.Join(repo, "one.go")
	if result.FilesSkipped != 1 || len(result.Errors) != 1 || !strings.Contains(result.Errors[0], path) {
		t.Errorf("skipped %d, errors %v; want the full scan to retry and name one.go", result.FilesSkipped, result.Errors)
	}
	if got := mustLastIndex(t, storage); !got.Incomplete {
		t.Error("a failed recovery cleared Incomplete")
	}
	if s := CheckStaleness(ctx, storage, repo); s.Fresh() || s.Reason != StalenessReasonIncompleteRebuild {
		t.Errorf("CheckStaleness = %s/%s, want non-fresh incomplete_rebuild", s.State, s.Reason)
	}

	embedder.marker = "\x00never"
	result, err = mgr.UpdateGit(ctx, repo, "HEAD", UpdateOptions{Domain: "code"})
	if err != nil {
		t.Fatalf("UpdateGit after the file recovered: %v", err)
	}
	if result.Mode != "full" || result.FilesUpdated != 1 || result.FilesSkipped != 0 {
		t.Errorf("successful recovery = %+v, want one updated file in full mode", result)
	}
	if got := mustLastIndex(t, storage); got.Incomplete || got.Commit != gitHead(t, repo) {
		t.Errorf("record after successful recovery = %+v, want complete at HEAD", got)
	}
	chunks, err := storage.GetChunksByFilePath(ctx, path)
	if err != nil || len(chunks) != 1 || chunks[0].Name != "One" {
		t.Errorf("one.go chunks after recovery = %+v, err %v; want its function indexed", chunks, err)
	}
}

// TestUpdateGit_FailedFileKeepsItsOldChunks defends a changed file that fails
// to re-index under `index-update`: its old chunks were deleted before the new
// ones were embedded, so a file named in Errors had also dropped out of search.
// The file must stay searchable as it was indexed until a re-index succeeds.
func TestUpdateGit_FailedFileKeepsItsOldChunks(t *testing.T) {
	repo := t.TempDir()
	gitRun(t, repo, "init")
	commitGoFile(t, repo, "one.go", "One")
	ctx := context.Background()

	storage := newFileStorage(t)
	embedder := &failingEmbedder{trackingEmbedder: trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, marker: "Broken"}
	mgr := NewIndexManager(storage, embedder, goFactory())
	if _, err := mgr.Index(ctx, repo, IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}
	path := filepath.Join(repo, "one.go")
	before, err := storage.GetChunksByFilePath(ctx, path)
	if err != nil || len(before) == 0 {
		t.Fatalf("one.go indexed no chunks (err %v); the test needs some to keep", err)
	}

	// The edit renames the function to one the embedder rejects.
	commitGoFile(t, repo, "one.go", "Broken")
	result, err := mgr.UpdateGit(ctx, repo, "HEAD~1", UpdateOptions{Domain: "code"})
	if err != nil {
		t.Fatalf("UpdateGit: %v", err)
	}
	if result.FilesSkipped != 1 || len(result.Errors) != 1 || !strings.Contains(result.Errors[0], path) {
		t.Fatalf("UpdateGit skipped %d, errors %v; the test needs one.go to fail", result.FilesSkipped, result.Errors)
	}
	if result.ChunksRemoved != 0 {
		t.Errorf("ChunksRemoved = %d for a file that failed, want 0", result.ChunksRemoved)
	}

	after, err := storage.GetChunksByFilePath(ctx, path)
	if err != nil {
		t.Fatalf("GetChunksByFilePath: %v", err)
	}
	if len(after) != len(before) || after[0].Name != "One" {
		t.Errorf("one.go chunks after the failed update = %+v, want the old ones %+v", after, before)
	}

	// Once the embedder accepts it, the update replaces the old chunks.
	embedder.marker = "\x00never"
	result, err = mgr.UpdateGit(ctx, repo, "HEAD~1", UpdateOptions{Domain: "code"})
	if err != nil {
		t.Fatalf("UpdateGit: %v", err)
	}
	if result.FilesUpdated != 1 || result.ChunksRemoved == 0 {
		t.Errorf("clean UpdateGit updated %d files, removed %d chunks; want 1 and the old chunks", result.FilesUpdated, result.ChunksRemoved)
	}
	after, err = storage.GetChunksByFilePath(ctx, path)
	if err != nil {
		t.Fatalf("GetChunksByFilePath: %v", err)
	}
	for _, c := range after {
		if c.Name == "One" {
			t.Errorf("the old chunk survived a successful update: %+v", after)
		}
	}
}
