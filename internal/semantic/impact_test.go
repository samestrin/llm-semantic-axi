package semantic

import (
	"context"
	"path/filepath"
	"testing"
)

// TestIsTestFileMatchesExcludeTestsPatterns defends impact's test-file counts
// against drifting from the file and directory conventions used by ExcludeTests.
func TestIsTestFileMatchesExcludeTestsPatterns(t *testing.T) {
	for _, path := range []string{
		"service_test.go", "pkg/service.test.ts", "pkg/test_helper.py",
		filepath.Join("pkg", "tests", "service.go"), filepath.Join("pkg", "__tests__", "service.js"),
	} {
		if !IsTestFile(path) {
			t.Errorf("IsTestFile(%q) = false, want true", path)
		}
	}
	for _, path := range []string{"service.go", "pkg/testimony/service.go", "latest/service.ts"} {
		if IsTestFile(path) {
			t.Errorf("IsTestFile(%q) = true, want false", path)
		}
	}
}

// TestGetChunksByNameReturnsEveryRootInStableOrder defends impact's bare-name
// roots: every same-named chunk is returned with its location and stable sym.
func TestGetChunksByNameReturnsEveryRootInStableOrder(t *testing.T) {
	storage, cleanup := createTestSQLiteStorage(t)
	defer cleanup()
	ctx := context.Background()
	if err := storage.CreateBatch(ctx, []ChunkWithEmbedding{
		{Chunk: Chunk{ID: "later", FilePath: "b.go", Type: ChunkFunction, Name: "Shared", Sym: "sym-b", StartLine: 1, Language: "go"}, Embedding: []float32{0.1}},
		{Chunk: Chunk{ID: "first", FilePath: "a.go", Type: ChunkFunction, Name: "Shared", Sym: "sym-a", StartLine: 8, Language: "go"}, Embedding: []float32{0.2}},
	}); err != nil {
		t.Fatalf("CreateBatch: %v", err)
	}
	chunks, err := RefStorage(storage).GetChunksByName(ctx, "Shared")
	if err != nil {
		t.Fatalf("GetChunksByName: %v", err)
	}
	if len(chunks) != 2 || chunks[0].ID != "first" || chunks[1].ID != "later" || chunks[0].Sym != "sym-a" {
		t.Errorf("GetChunksByName = %+v, want stable file/line order and syms", chunks)
	}
}
