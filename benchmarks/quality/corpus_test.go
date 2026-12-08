package quality

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samestrin/llm-semantic-axi/v2/benchmarks"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// Defends the outside-corpus guard in indexWithOptions. A reused index
// database can already hold chunks from another root; an in-place update
// keeps them, and without the guard their paths would come back as "../..."
// labels that resolve to nothing, or be scored as part of the corpus.
func TestIndexRefusesAChunkOutsideTheCorpus(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "elsewhere.go")
	emb := embedder{benchmarks.HashEmbedder{Dims: 64}}
	dbPath := filepath.Join(t.TempDir(), "index.db")

	storage, err := semantic.NewSQLiteStorage(dbPath, emb.Dimensions())
	if err != nil {
		t.Fatal(err)
	}
	vec, _ := emb.Embed(ctx, "Elsewhere")
	chunk := semantic.Chunk{ID: "outside", FilePath: outside, Type: semantic.ChunkFunction, Name: "Elsewhere", Content: "func Elsewhere() {}", StartLine: 1, EndLine: 1, Language: "go"}
	if err := storage.Create(ctx, chunk, vec); err != nil {
		t.Fatal(err)
	}
	// A current-version record, so the update runs in place and keeps the chunk.
	if err := storage.SetLastIndex(ctx, semantic.LastIndex{IndexedAt: time.Now().UTC(), ChunkingVersion: semantic.CurrentChunkingVersion}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Close(); err != nil {
		t.Fatal(err)
	}

	chunks, err := indexWithOptions(ctx, root, dbPath, emb, semantic.IndexOptions{OverlapLines: 3, IncludeParentContext: true})
	if err == nil {
		t.Fatalf("indexed a chunk outside the corpus: %+v", chunks)
	}
	if !strings.Contains(err.Error(), "outside the corpus") || !strings.Contains(err.Error(), outside) {
		t.Errorf("err = %v, want one naming %s as outside the corpus", err, outside)
	}
	if chunks != nil {
		t.Errorf("returned %d chunks alongside the error", len(chunks))
	}
}
