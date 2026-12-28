package semantic

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

// TestGetCallerEdges_TargetsExactChunk defends the ID-keyed caller walk from
// merging same-named symbols or treating an unresolved receiver call as an edge.
func TestGetCallerEdges_TargetsExactChunk(t *testing.T) {
	storage, cleanup := createTestSQLiteStorage(t)
	defer cleanup()

	ctx := context.Background()
	chunks := []ChunkWithEmbedding{
		{Chunk: Chunk{ID: "target-a", FilePath: "target-a.go", Type: ChunkFunction, Name: "Shared", Sym: "sym-a", Content: "a", StartLine: 1, EndLine: 2, Language: "go"}, Embedding: []float32{0.1}},
		{Chunk: Chunk{ID: "target-b", FilePath: "target-b.go", Type: ChunkFunction, Name: "Shared", Sym: "sym-b", Content: "b", StartLine: 1, EndLine: 2, Language: "go"}, Embedding: []float32{0.2}},
		{Chunk: Chunk{ID: "caller-z", FilePath: "z.go", Type: ChunkFunction, Name: "Last", Content: "z", StartLine: 20, EndLine: 25, Language: "go"}, Embedding: []float32{0.3}},
		{Chunk: Chunk{ID: "caller-a30", FilePath: "a.go", Type: ChunkFunction, Name: "Second", Content: "a30", StartLine: 30, EndLine: 35, Language: "go"}, Embedding: []float32{0.4}},
		{Chunk: Chunk{ID: "caller-a10", FilePath: "a.go", Type: ChunkFunction, Name: "First", Content: "a10", StartLine: 10, EndLine: 15, Language: "go"}, Embedding: []float32{0.5}},
		{Chunk: Chunk{ID: "caller-b", FilePath: "b.go", Type: ChunkFunction, Name: "OtherTarget", Content: "b", StartLine: 15, EndLine: 20, Language: "go"}, Embedding: []float32{0.6}},
	}
	if err := storage.CreateBatch(ctx, chunks); err != nil {
		t.Fatalf("CreateBatch: %v", err)
	}

	rs := RefStorage(storage)
	if err := rs.StoreRefs(ctx, []ChunkRef{
		{ChunkID: "caller-z", RefType: RefCalls, RefName: "Shared", RefTargetID: "target-a"},
		{ChunkID: "caller-a30", RefType: RefCalls, RefName: "Shared", RefTargetID: "target-a"},
		{ChunkID: "caller-a10", RefType: RefCalls, RefName: "Shared", RefTargetID: "target-a"},
		{ChunkID: "caller-b", RefType: RefCalls, RefName: "Shared", RefTargetID: "target-b"},
		{ChunkID: "caller-b", RefType: RefUsesType, RefName: "Shared", RefTargetID: "target-a"},
		{ChunkID: "caller-b", RefType: RefCalls, RefName: "Shared"},
	}); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}

	// A legacy or externally-written name-match row can carry a target even
	// though StoreRefs now clears it. The read must still never expose it.
	if _, err := storage.db.ExecContext(ctx, `
		INSERT INTO chunk_refs (chunk_id, ref_type, ref_name, ref_base_name, ref_target_id, receiver)
		VALUES ('caller-b', 'calls_by_name', 'Shared', 'Shared', 'target-a', 'receiver')
	`); err != nil {
		t.Fatalf("inject calls_by_name row: %v", err)
	}

	edges, err := rs.GetCallerEdges(ctx, "target-a")
	if err != nil {
		t.Fatalf("GetCallerEdges(target-a): %v", err)
	}
	var gotIDs []string
	for _, edge := range edges {
		gotIDs = append(gotIDs, edge.ChunkID)
		if edge.RefType != RefCalls || edge.RefTargetID != "target-a" {
			t.Errorf("GetCallerEdges(target-a) returned unrelated edge: %+v", edge)
		}
	}
	if want := []string{"caller-a10", "caller-a30", "caller-z"}; !reflect.DeepEqual(gotIDs, want) {
		t.Fatalf("caller IDs = %v, want file/line order %v; edges: %+v", gotIDs, want, edges)
	}
	if edges[0].FilePath != "a.go" || edges[0].Name != "First" || edges[0].StartLine != 10 || edges[0].EndLine != 15 {
		t.Errorf("caller location = %+v, want a.go:10-15 First", edges[0])
	}

	other, err := rs.GetCallerEdges(ctx, "target-b")
	if err != nil {
		t.Fatalf("GetCallerEdges(target-b): %v", err)
	}
	if len(other) != 1 || other[0].ChunkID != "caller-b" || other[0].RefTargetID != "target-b" {
		t.Errorf("GetCallerEdges(target-b) = %+v, want only caller-b -> target-b", other)
	}
}

// TestGetChunksBySym defends exact stable-symbol lookup, including the unknown
// symbol case that must produce no chunk rather than a name-based substitute,
// and the legacy NULL-domain default matching a direct chunk read.
func TestGetChunksBySym(t *testing.T) {
	storage, cleanup := createTestSQLiteStorage(t)
	defer cleanup()

	ctx := context.Background()
	if err := storage.CreateBatch(ctx, []ChunkWithEmbedding{
		{Chunk: Chunk{ID: "one", FilePath: "b.go", Type: ChunkFunction, Name: "Shared", Sym: "sym-one", Signature: "func Shared()", Content: "one", StartLine: 8, EndLine: 9, Language: "go"}, Embedding: []float32{0.1}},
		{Chunk: Chunk{ID: "two", FilePath: "a.go", Type: ChunkMethod, Name: "Shared", Sym: "sym-two", Signature: "func (T) Shared()", Content: "two", StartLine: 4, EndLine: 6, Language: "go"}, Embedding: []float32{0.2}},
	}); err != nil {
		t.Fatalf("CreateBatch: %v", err)
	}
	if _, err := storage.db.ExecContext(ctx, `UPDATE chunks SET domain = NULL WHERE id = 'two'`); err != nil {
		t.Fatalf("store a legacy NULL domain: %v", err)
	}

	rs := RefStorage(storage)
	chunks, err := rs.GetChunksBySym(ctx, "sym-two")
	if err != nil {
		t.Fatalf("GetChunksBySym(sym-two): %v", err)
	}
	if len(chunks) != 1 {
		t.Fatalf("GetChunksBySym(sym-two) returned %d chunks, want 1: %+v", len(chunks), chunks)
	}
	got := chunks[0]
	if got.ID != "two" || got.Name != "Shared" || got.Sym != "sym-two" || got.Type != ChunkMethod || got.FilePath != "a.go" || got.StartLine != 4 || got.EndLine != 6 || got.Signature != "func (T) Shared()" || got.Content != "two" {
		t.Errorf("GetChunksBySym(sym-two) = %+v, want complete chunk two", got)
	}
	direct, err := storage.Read(ctx, "two")
	if err != nil {
		t.Fatalf("Read(two): %v", err)
	}
	if got.Domain != "code" || got.Domain != direct.Domain {
		t.Errorf("GetChunksBySym domain = %q, Read domain = %q; want both code", got.Domain, direct.Domain)
	}

	unknown, err := rs.GetChunksBySym(ctx, "sym-unknown")
	if err != nil {
		t.Fatalf("GetChunksBySym(sym-unknown): %v", err)
	}
	if len(unknown) != 0 {
		t.Errorf("GetChunksBySym(sym-unknown) = %+v, want no chunks", unknown)
	}
}

// TestSQLiteStorage_NewRefReadsRejectedAfterClose defends the closed-store
// sentinel on both new reads instead of letting a closed SQLite handle leak an
// implementation-specific SQL error.
func TestSQLiteStorage_NewRefReadsRejectedAfterClose(t *testing.T) {
	storage, cleanup := createTestSQLiteStorage(t)
	defer cleanup()

	if err := storage.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	ctx := context.Background()
	if _, err := storage.GetCallerEdges(ctx, "target"); !errors.Is(err, ErrStorageClosed) {
		t.Errorf("GetCallerEdges on a closed store = %v, want ErrStorageClosed", err)
	}
	if _, err := storage.GetChunksBySym(ctx, "sym"); !errors.Is(err, ErrStorageClosed) {
		t.Errorf("GetChunksBySym on a closed store = %v, want ErrStorageClosed", err)
	}
}

// TestLexicalIndex_NewRefReadsRejectedAfterClose defends the same closed-store
// contract on the sidecar that serves Qdrant's delegated reads.
func TestLexicalIndex_NewRefReadsRejectedAfterClose(t *testing.T) {
	idx, err := NewLexicalIndex(":memory:", 4)
	if err != nil {
		t.Fatalf("NewLexicalIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	if err := idx.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	ctx := context.Background()
	if _, err := idx.GetCallerEdges(ctx, "target"); !errors.Is(err, ErrStorageClosed) {
		t.Errorf("GetCallerEdges on a closed index = %v, want ErrStorageClosed", err)
	}
	if _, err := idx.GetChunksBySym(ctx, "sym"); !errors.Is(err, ErrStorageClosed) {
		t.Errorf("GetChunksBySym on a closed index = %v, want ErrStorageClosed", err)
	}
}
