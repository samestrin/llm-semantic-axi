package semantic

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

// symbolLanguagesChunks gives "Shared" a chunk in Go, which has an edge, and in
// Python, which has none, so one lookup must report both answers. "Handler" is
// only a Go var's file chunk, and "Mixed" is a Go file chunk and a function.
var symbolLanguagesChunks = []Chunk{
	{ID: "go-handler", FilePath: "a.go", Type: ChunkFile, Name: "Handler", Content: "var Handler = f", StartLine: 3, EndLine: 3, Language: "go"},
	{ID: "go-mixed-var", FilePath: "a.go", Type: ChunkFile, Name: "Mixed", Content: "var Mixed = 1", StartLine: 4, EndLine: 4, Language: "go"},
	{ID: "go-mixed-fn", FilePath: "b.go", Type: ChunkFunction, Name: "Mixed", Content: "x", StartLine: 4, EndLine: 5, Language: "go"},
	{ID: "go-shared", FilePath: "a.go", Type: ChunkFunction, Name: "Shared", Content: "x", StartLine: 1, EndLine: 2, Language: "go"},
	{ID: "go-callee", FilePath: "b.go", Type: ChunkFunction, Name: "Callee", Content: "x", StartLine: 1, EndLine: 2, Language: "go"},
	{ID: "py-shared", FilePath: "c.py", Type: ChunkFunction, Name: "Shared", Content: "x", StartLine: 1, EndLine: 2, Language: "py"},
}

var symbolLanguagesRefs = []ChunkRef{{ChunkID: "go-shared", RefType: RefCalls, RefName: "Callee"}}

// assertSymbolLanguages defends the lookup `callers` and `refs` use to tell an
// empty answer apart. Reporting Python as having edges would turn "not indexed
// for edges" back into a false "none exist"; reporting an unknown name as
// indexed would hide "symbol not indexed".
func assertSymbolLanguages(t *testing.T, rs RefStorage) {
	t.Helper()
	ctx := context.Background()

	got, err := rs.SymbolLanguages(ctx, "Shared")
	if err != nil {
		t.Fatalf("SymbolLanguages: %v", err)
	}
	want := []SymbolLanguage{{Language: "go", HasEdges: true, HasCallEdges: true}, {Language: "py", HasEdges: false}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SymbolLanguages(Shared) = %+v, want %+v", got, want)
	}

	// Epic 59 T2: a name held only by file chunks, which no edge leaves or
	// reaches, must say so, or `callers Handler` reads Go's edges as covering
	// it and answers "none recorded". One function chunk beside it clears it.
	for name, want := range map[string][]SymbolLanguage{
		"Handler": {{Language: "go", HasEdges: true, HasCallEdges: true, FileChunksOnly: true}},
		"Mixed":   {{Language: "go", HasEdges: true, HasCallEdges: true}},
	} {
		got, err := rs.SymbolLanguages(ctx, name)
		if err != nil {
			t.Fatalf("SymbolLanguages(%s): %v", name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("SymbolLanguages(%s) = %+v, want %+v", name, got, want)
		}
	}

	none, err := rs.SymbolLanguages(ctx, "Missing")
	if err != nil {
		t.Fatalf("SymbolLanguages(Missing): %v", err)
	}
	if len(none) != 0 {
		t.Errorf("SymbolLanguages(Missing) = %+v, want none", none)
	}
}

func TestSQLiteStorage_SymbolLanguages(t *testing.T) {
	storage, cleanup := createTestSQLiteStorage(t)
	defer cleanup()
	ctx := context.Background()

	batch := make([]ChunkWithEmbedding, 0, len(symbolLanguagesChunks))
	for _, c := range symbolLanguagesChunks {
		batch = append(batch, ChunkWithEmbedding{Chunk: c, Embedding: []float32{0.1}})
	}
	if err := storage.CreateBatch(ctx, batch); err != nil {
		t.Fatalf("CreateBatch: %v", err)
	}
	if err := storage.StoreRefs(ctx, symbolLanguagesRefs); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}

	assertSymbolLanguages(t, storage)

	if err := storage.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := storage.SymbolLanguages(ctx, "Shared"); !errors.Is(err, ErrStorageClosed) {
		t.Errorf("SymbolLanguages on a closed store = %v, want ErrStorageClosed", err)
	}
}

func TestLexicalIndex_SymbolLanguages(t *testing.T) {
	idx, err := NewLexicalIndex(":memory:", 4)
	if err != nil {
		t.Fatalf("NewLexicalIndex: %v", err)
	}
	ctx := context.Background()

	if err := idx.IndexBatch(ctx, symbolLanguagesChunks); err != nil {
		t.Fatalf("IndexBatch: %v", err)
	}
	if err := idx.StoreRefs(ctx, symbolLanguagesRefs); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}

	assertSymbolLanguages(t, idx)

	if err := idx.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := idx.SymbolLanguages(ctx, "Shared"); !errors.Is(err, ErrStorageClosed) {
		t.Errorf("SymbolLanguages on a closed index = %v, want ErrStorageClosed", err)
	}
}

// TestQdrantStorage_SymbolLanguagesDelegateToParallelIndex: Qdrant serves refs
// from its parallel SQLite index, so the lookup has to go there too.
func TestQdrantStorage_SymbolLanguagesDelegateToParallelIndex(t *testing.T) {
	storage, _ := newFakeQdrantStorage(t, "symbol-languages", 4)
	ctx := context.Background()

	for _, c := range symbolLanguagesChunks {
		if err := storage.Create(ctx, c, []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("Create %s: %v", c.ID, err)
		}
	}
	if err := storage.StoreRefs(ctx, symbolLanguagesRefs); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}

	assertSymbolLanguages(t, storage)
}

// TestSymbolLanguages_ImportEdgesAreNotCallEdges defends the `callers`
// diagnosis against a language whose chunker records imports but no calls.
// Counting the import as an edge would report "recorded in the call graph" for
// a language whose calls were never indexed, so an empty answer would read as
// "none exist". `refs` answers from any edge, so HasEdges still counts it.
func TestSymbolLanguages_ImportEdgesAreNotCallEdges(t *testing.T) {
	storage, cleanup := createTestSQLiteStorage(t)
	defer cleanup()
	ctx := context.Background()

	chunk := Chunk{ID: "rb-run", FilePath: "a.rb", Type: ChunkFunction, Name: "Run", Content: "x", StartLine: 1, EndLine: 2, Language: "rb"}
	if err := storage.CreateBatch(ctx, []ChunkWithEmbedding{{Chunk: chunk, Embedding: []float32{0.1}}}); err != nil {
		t.Fatalf("CreateBatch: %v", err)
	}
	if err := storage.StoreRefs(ctx, []ChunkRef{{ChunkID: "rb-run", RefType: RefImports, RefName: "json"}}); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}

	got, err := storage.SymbolLanguages(ctx, "Run")
	if err != nil {
		t.Fatalf("SymbolLanguages: %v", err)
	}
	want := []SymbolLanguage{{Language: "rb", HasEdges: true, HasCallEdges: false}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SymbolLanguages(Run) = %+v, want %+v", got, want)
	}
}
