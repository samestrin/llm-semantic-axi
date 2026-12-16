package semantic

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func storedChunksNamed(t *testing.T, storage Storage, name string) []Chunk {
	t.Helper()
	chunks, err := storage.List(context.Background(), ListOptions{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	var matches []Chunk
	for _, chunk := range chunks {
		if chunk.Name == name {
			matches = append(matches, chunk)
		}
	}
	return matches
}

// Defends the stable symbol ID through a real forced reindex: neither the
// changed body nor the declaration's move may change the method's stored sym.
func TestIndexManager_SymbolIDSurvivesBodyEdit(t *testing.T) {
	for name, newBackend := range chunkingBackends() {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "server.go")
			v1 := `package sample

type Server struct{}

func (s *Server) Handle() int {
	return 1
}
`
			v2 := `package sample

type Server struct{}

const answer = 2

func (s *Server) Handle() int {
	return answer
}
`
			if err := os.WriteFile(path, []byte(v1), 0644); err != nil {
				t.Fatal(err)
			}
			backend := newBackend(t)
			manager := NewIndexManager(backend.storage, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())
			ctx := context.Background()
			if _, err := manager.Index(ctx, dir, IndexOptions{}); err != nil {
				t.Fatalf("Index() error = %v", err)
			}
			before := storedChunksNamed(t, backend.storage, "Handle")
			if len(before) != 1 || before[0].Sym == "" {
				t.Fatalf("stored Handle chunks = %+v, want one with a sym", before)
			}

			if err := os.WriteFile(path, []byte(v2), 0644); err != nil {
				t.Fatal(err)
			}
			if _, err := manager.Index(ctx, dir, IndexOptions{Force: true}); err != nil {
				t.Fatalf("Index(--force) error = %v", err)
			}
			after := storedChunksNamed(t, backend.storage, "Handle")
			if len(after) != 1 {
				t.Fatalf("stored Handle chunks after edit = %+v, want one", after)
			}
			if after[0].Sym != before[0].Sym {
				t.Errorf("sym changed across body edit: before %q, after %q", before[0].Sym, after[0].Sym)
			}
			if after[0].StartLine <= before[0].StartLine {
				t.Fatalf("fixture did not move the method: before line %d, after line %d", before[0].StartLine, after[0].StartLine)
			}
		})
	}
}

// Defends receiver-aware and ordinal-aware symbol IDs as written by indexing:
// methods with one name on different receivers differ, and exact duplicate
// declarations receive different source-order ordinals.
func TestIndexManager_SymbolIDDistinguishesReceiversAndExactDuplicates(t *testing.T) {
	dir := t.TempDir()
	source := `package sample

type First struct{}
type Second struct{}

func (First) Same() {}
func (Second) Same() {}

func Duplicate() { println("same") }
func Duplicate() { println("same") }
`
	if err := os.WriteFile(filepath.Join(dir, "duplicates.go"), []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
	storage := newFileStorage(t)
	manager := NewIndexManager(storage, &trackingEmbedder{embedding: []float32{0.1, 0.2, 0.3, 0.4}}, goFactory())
	if _, err := manager.Index(context.Background(), dir, IndexOptions{}); err != nil {
		t.Fatalf("Index() error = %v", err)
	}

	for _, name := range []string{"Same", "Duplicate"} {
		chunks := storedChunksNamed(t, storage, name)
		if len(chunks) != 2 {
			t.Fatalf("%s chunks = %+v, want two", name, chunks)
		}
		if chunks[0].Sym == "" || chunks[1].Sym == "" || chunks[0].Sym == chunks[1].Sym {
			t.Errorf("%s syms = %q and %q, want two different non-empty IDs", name, chunks[0].Sym, chunks[1].Sym)
		}
	}
}

// Defends the receiver's role in the duplicate key: a method on Second keeps
// ordinal one regardless of how many same-named methods First declares.
func TestAssignSymbolIDsScopesDuplicateOrdinalByReceiver(t *testing.T) {
	secondOnly := []Chunk{{FilePath: "a.go", Name: "Same", Type: ChunkMethod, Signature: "func (Second) Same()", StartLine: 20}}
	assignSymbolIDs(secondOnly)
	chunks := []Chunk{
		{FilePath: "a.go", Name: "Same", Type: ChunkMethod, Signature: "func (First) Same()", StartLine: 1},
		{FilePath: "a.go", Name: "Same", Type: ChunkMethod, Signature: "func (Second) Same()", StartLine: 20},
		{FilePath: "a.go", Name: "Same", Type: ChunkMethod, Signature: "func (First) Same()", StartLine: 30},
	}
	assignSymbolIDs(chunks)
	if chunks[1].Sym != secondOnly[0].Sym {
		t.Errorf("Second.Same sym = %q with another receiver present, %q alone; receiver did not scope the ordinal", chunks[1].Sym, secondOnly[0].Sym)
	}
	if chunks[0].Sym == chunks[2].Sym {
		t.Errorf("two exact First.Same declarations share sym %q", chunks[0].Sym)
	}
}

// Defends source-order ordinals independently of chunker return order: the
// earlier declaration must retain ordinal one when the slice is reversed.
func TestAssignSymbolIDsOrdersDuplicatesBySourcePosition(t *testing.T) {
	ordered := []Chunk{
		{FilePath: "a.go", Name: "Duplicate", Type: ChunkFunction, StartLine: 10},
		{FilePath: "a.go", Name: "Duplicate", Type: ChunkFunction, StartLine: 20},
	}
	reversed := []Chunk{ordered[1], ordered[0]}
	assignSymbolIDs(ordered)
	assignSymbolIDs(reversed)
	if reversed[0].Sym != ordered[1].Sym || reversed[1].Sym != ordered[0].Sym {
		t.Errorf("reversed declarations got syms %q and %q, want %q and %q", reversed[0].Sym, reversed[1].Sym, ordered[1].Sym, ordered[0].Sym)
	}
}

// Defends the unambiguous field encoding: concatenating these path/name pairs
// without boundaries would collide even though they name different symbols.
func TestAssignSymbolIDsFieldBoundariesCannotCollide(t *testing.T) {
	chunks := []Chunk{
		{FilePath: "a", Name: "bc", Type: ChunkFunction},
		{FilePath: "ab", Name: "c", Type: ChunkFunction},
	}
	assignSymbolIDs(chunks)
	if chunks[0].Sym == chunks[1].Sym {
		t.Errorf("different path/name tuples share sym %q", chunks[0].Sym)
	}
}

// Defends sym through every SQLite chunk read path this change touches, and
// through in-place update, so no caller reconstructs a chunk without its ID.
func TestSQLiteStorage_SymbolIDRoundTrip(t *testing.T) {
	storage := newFileStorage(t)
	ctx := context.Background()
	chunk := Chunk{ID: "one", FilePath: "a.go", Name: "One", Type: ChunkFunction, Content: "func One() {}", Sym: "stable-one"}
	embedding := []float32{1, 0, 0, 0}
	if err := storage.Create(ctx, chunk, embedding); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	read, err := storage.Read(ctx, chunk.ID)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if read.Sym != chunk.Sym {
		t.Errorf("Read().Sym = %q, want %q", read.Sym, chunk.Sym)
	}
	vectorResults, err := storage.Search(ctx, embedding, SearchOptions{})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(vectorResults) != 1 || vectorResults[0].Chunk.Sym != chunk.Sym {
		t.Errorf("Search() results = %+v, want one result with sym %q", vectorResults, chunk.Sym)
	}
	lexicalResults, err := storage.LexicalSearch(ctx, "One", LexicalSearchOptions{})
	if err != nil {
		t.Fatalf("LexicalSearch() error = %v", err)
	}
	if len(lexicalResults) != 1 || lexicalResults[0].Chunk.Sym != chunk.Sym {
		t.Errorf("LexicalSearch() results = %+v, want one result with sym %q", lexicalResults, chunk.Sym)
	}

	chunk.Sym = "updated-one"
	if err := storage.Update(ctx, chunk, embedding); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	read, err = storage.Read(ctx, chunk.ID)
	if err != nil {
		t.Fatalf("Read() after Update error = %v", err)
	}
	if read.Sym != chunk.Sym {
		t.Errorf("Read().Sym after Update = %q, want %q", read.Sym, chunk.Sym)
	}
}

// Defends sym persistence in the Qdrant payload and in its parallel SQLite FTS
// mirror, which later symbol lookups read.
func TestQdrantStorage_SymbolIDRoundTrip(t *testing.T) {
	storage, fq := newFakeQdrantStorage(t, "symbol_round_trip", 4)
	chunk := Chunk{ID: "one", FilePath: "a.go", Name: "One", Type: ChunkFunction, Sym: "stable-one"}
	if err := storage.Create(context.Background(), chunk, []float32{1, 0, 0, 0}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	got, err := storage.Read(context.Background(), chunk.ID)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if got.Sym != chunk.Sym {
		t.Errorf("Read().Sym = %q, want %q", got.Sym, chunk.Sym)
	}
	payload := fq.payloadOf("symbol_round_trip", stringToUUID(chunk.ID))
	if sym := payload["sym"].GetStringValue(); sym != chunk.Sym {
		t.Errorf("Qdrant payload sym = %q, want %q", sym, chunk.Sym)
	}
	var mirrored string
	if err := storage.parallelFTS.db.QueryRow(`SELECT sym FROM chunks WHERE id = ?`, chunk.ID).Scan(&mirrored); err != nil {
		t.Fatalf("read parallel FTS sym: %v", err)
	}
	if mirrored != chunk.Sym {
		t.Errorf("parallel FTS sym = %q, want %q", mirrored, chunk.Sym)
	}
}

// Defends the additive sym migration in both SQLite schemas: an old row keeps
// its data, the new lookup column and index appear, and reopening is idempotent.
func TestSQLiteSymbolColumnMigration(t *testing.T) {
	for _, name := range []string{"storage", "lexical"} {
		t.Run(name, func(t *testing.T) {
			db, dbPath := legacyChunksDB(t)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			for open := 0; open < 2; open++ {
				var opened *sql.DB
				switch name {
				case "storage":
					storage, err := NewSQLiteStorage(dbPath, 4)
					if err != nil {
						t.Fatalf("NewSQLiteStorage() open %d error = %v", open+1, err)
					}
					opened = storage.db
				case "lexical":
					index, err := NewLexicalIndex(dbPath, 4)
					if err != nil {
						t.Fatalf("NewLexicalIndex() open %d error = %v", open+1, err)
					}
					opened = index.db
				}

				var columns int
				if err := opened.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('chunks') WHERE name = 'sym'`).Scan(&columns); err != nil {
					t.Fatal(err)
				}
				if columns != 1 {
					t.Errorf("open %d sym column count = %d, want 1", open+1, columns)
				}
				var indexes int
				if err := opened.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_chunks_sym'`).Scan(&indexes); err != nil {
					t.Fatal(err)
				}
				if indexes != 1 {
					t.Errorf("open %d idx_chunks_sym count = %d, want 1", open+1, indexes)
				}
				var oldName string
				if err := opened.QueryRow(`SELECT name FROM chunks WHERE id = 'old'`).Scan(&oldName); err != nil {
					t.Fatal(err)
				}
				if oldName != "Old" {
					t.Errorf("old row name = %q, want Old", oldName)
				}
				if err := opened.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
