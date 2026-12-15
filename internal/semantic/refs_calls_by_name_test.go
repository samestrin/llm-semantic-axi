package semantic

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// callsByNameChunks gives "Run" one call through a receiver, s.store.Save(),
// and one resolved call to "Helper". "Save" is the only chunk with that name,
// so a name-based resolver would happily link the receiver call to it.
var callsByNameChunks = []Chunk{
	{ID: "run", FilePath: "a.go", Type: ChunkFunction, Name: "Run", Content: "x", StartLine: 1, EndLine: 5, Language: "go"},
	{ID: "save", FilePath: "b.go", Type: ChunkMethod, Name: "Save", Content: "x", StartLine: 1, EndLine: 2, Language: "go"},
	{ID: "helper", FilePath: "c.go", Type: ChunkFunction, Name: "Helper", Content: "x", StartLine: 1, EndLine: 2, Language: "go"},
}

// callsByNameRefs stores the receiver call with a target already set, as a
// careless writer might: storing must drop it, not keep it.
var callsByNameRefs = []ChunkRef{
	{ChunkID: "run", RefType: RefCallsByName, RefName: "Save", Receiver: "s.store", RefTargetID: "save"},
	{ChunkID: "run", RefType: RefCalls, RefName: "Helper"},
}

// assertCallsByNameRoundTrip defends Epic 28.2 T1. A calls_by_name row is a
// name match, not a resolved call: if it gained a ref_target_id it would turn
// into a confident caller edge the index cannot back, and if `refs` listed it
// the resolved and typed-edge view would mix in guesses. The receiver text has
// to survive the round trip, because it is what lets a reader judge the match.
func assertCallsByNameRoundTrip(t *testing.T, rs RefStorage) {
	t.Helper()
	ctx := context.Background()

	if err := rs.StoreRefs(ctx, callsByNameRefs); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}

	// Before any resolve pass: the link the writer supplied is not stored, so
	// a resolve that fails or never runs cannot leave a false caller behind.
	stored, err := rs.GetRefs(ctx, "run")
	if err != nil {
		t.Fatalf("GetRefs before resolve: %v", err)
	}
	for _, r := range stored {
		if r.RefType == RefCallsByName && r.RefTargetID != "" {
			t.Errorf("StoreRefs kept the calls_by_name link to %q; it must store none", r.RefTargetID)
		}
	}
	if got, err := rs.GetCallers(ctx, "save"); err != nil || len(got) != 0 {
		t.Errorf("GetCallers(save) before resolve = %+v, %v; want none", got, err)
	}

	if err := rs.ResolveRefs(ctx); err != nil {
		t.Fatalf("ResolveRefs: %v", err)
	}

	out, err := rs.GetRefs(ctx, "run")
	if err != nil {
		t.Fatalf("GetRefs: %v", err)
	}
	var byName, calls []ChunkRef
	for _, r := range out {
		switch r.RefType {
		case RefCallsByName:
			byName = append(byName, r)
		case RefCalls:
			calls = append(calls, r)
		}
	}
	if len(byName) != 1 {
		t.Fatalf("GetRefs(run) holds %d calls_by_name rows, want 1: %+v", len(byName), out)
	}
	if byName[0].RefName != "Save" || byName[0].Receiver != "s.store" {
		t.Errorf("calls_by_name row = %+v, want RefName Save, Receiver s.store", byName[0])
	}
	if byName[0].RefTargetID != "" {
		t.Errorf("calls_by_name row linked to %q; a name match must never get a ref_target_id", byName[0].RefTargetID)
	}
	if len(calls) != 1 || calls[0].RefTargetID != "helper" || calls[0].Receiver != "" {
		t.Errorf("calls rows = %+v, want one resolved edge to helper with no receiver", calls)
	}

	// Nothing arrives at Save: neither by chunk ID nor by name.
	if got, err := rs.GetCallers(ctx, "save"); err != nil || len(got) != 0 {
		t.Errorf("GetCallers(save) = %+v, %v; want none", got, err)
	}
	if got, err := rs.GetCallersByName(ctx, "Save"); err != nil || len(got) != 0 {
		t.Errorf("GetCallersByName(Save) = %+v, %v; want none", got, err)
	}

	// refs lists the typed edge and not the name match.
	edges, err := rs.GetRefsByName(ctx, "Run")
	if err != nil {
		t.Fatalf("GetRefsByName: %v", err)
	}
	if len(edges) != 1 || edges[0].RefType != RefCalls || edges[0].RefName != "Helper" {
		t.Errorf("GetRefsByName(Run) = %+v, want only the calls edge to Helper", edges)
	}

	// A second resolve pass leaves it unlinked too.
	if err := rs.ResolveRefs(ctx); err != nil {
		t.Fatalf("second ResolveRefs: %v", err)
	}
	out, err = rs.GetRefs(ctx, "run")
	if err != nil {
		t.Fatalf("GetRefs after second resolve: %v", err)
	}
	for _, r := range out {
		if r.RefType == RefCallsByName && r.RefTargetID != "" {
			t.Errorf("second resolve linked the calls_by_name row to %q", r.RefTargetID)
		}
	}
}

func TestSQLiteStorage_CallsByNameRoundTrip(t *testing.T) {
	storage, err := NewSQLiteStorage(filepath.Join(t.TempDir(), "refs.db"), 4)
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()
	for _, c := range callsByNameChunks {
		if err := storage.Create(context.Background(), c, []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("Create %s: %v", c.ID, err)
		}
	}
	assertCallsByNameRoundTrip(t, storage)
}

func TestLexicalIndex_CallsByNameRoundTrip(t *testing.T) {
	idx, err := NewLexicalIndex(":memory:", 4)
	if err != nil {
		t.Fatalf("NewLexicalIndex: %v", err)
	}
	defer func() {
		if err := idx.Close(); err != nil {
			t.Errorf("close idx: %v", err)
		}
	}()
	if err := idx.IndexBatch(context.Background(), callsByNameChunks); err != nil {
		t.Fatalf("IndexBatch: %v", err)
	}
	assertCallsByNameRoundTrip(t, idx)
}

// TestQdrantStorage_CallsByNameRoundTrip runs the same contract on the Qdrant
// path, which serves references from its parallel sqlite index.
func TestQdrantStorage_CallsByNameRoundTrip(t *testing.T) {
	storage, _ := newFakeQdrantStorage(t, "calls_by_name", 4)
	for _, c := range callsByNameChunks {
		if err := storage.Create(context.Background(), c, []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("Create %s: %v", c.ID, err)
		}
	}
	assertCallsByNameRoundTrip(t, storage)
}

// TestSymbolLanguages_CallsByNameIsNotAnEdge defends the empty-answer
// distinction. HasEdges is what `refs` answers from, and refs does not list
// name matches, so a language whose only rows are calls_by_name must still
// report no edges; otherwise an empty refs answer reads as "none exist".
func TestSymbolLanguages_CallsByNameIsNotAnEdge(t *testing.T) {
	idx, err := NewLexicalIndex(":memory:", 4)
	if err != nil {
		t.Fatalf("NewLexicalIndex: %v", err)
	}
	defer func() {
		if err := idx.Close(); err != nil {
			t.Errorf("close idx: %v", err)
		}
	}()
	ctx := context.Background()
	if err := idx.IndexBatch(ctx, []Chunk{
		{ID: "py-run", FilePath: "a.py", Type: ChunkFunction, Name: "run", Content: "x", StartLine: 1, EndLine: 2, Language: "py"},
	}); err != nil {
		t.Fatalf("IndexBatch: %v", err)
	}
	if err := idx.StoreRefs(ctx, []ChunkRef{
		{ChunkID: "py-run", RefType: RefCallsByName, RefName: "save", Receiver: "self.db"},
	}); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}
	got, err := idx.SymbolLanguages(ctx, "run")
	if err != nil {
		t.Fatalf("SymbolLanguages: %v", err)
	}
	if len(got) != 1 || got[0].HasEdges || got[0].HasCallEdges {
		t.Errorf("SymbolLanguages(run) = %+v, want py with no edges", got)
	}
}

// TestSQLiteStorage_ReadsIndexWithoutReceiverColumn defends an index written
// before calls_by_name existed: its chunk_refs table has no receiver column.
// Opening it must add the column, keep the old edges readable with an empty
// receiver, and accept new calls_by_name rows.
func TestSQLiteStorage_ReadsIndexWithoutReceiverColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre-receiver.db")

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE chunks (
			id TEXT PRIMARY KEY,
			file_path TEXT NOT NULL,
			type TEXT NOT NULL,
			name TEXT NOT NULL,
			signature TEXT,
			content TEXT,
			start_line INTEGER,
			end_line INTEGER,
			language TEXT,
			domain TEXT DEFAULT 'code',
			embedding BLOB,
			file_mtime INTEGER,
			content_hash TEXT
		);
		CREATE TABLE chunk_refs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			chunk_id TEXT NOT NULL,
			ref_type TEXT NOT NULL,
			ref_name TEXT NOT NULL,
			ref_base_name TEXT,
			ref_target_id TEXT
		);
		INSERT INTO chunks (id, file_path, type, name, content, start_line, end_line, language)
		VALUES ('caller', 'a.go', 'function', 'Caller', 'x', 1, 2, 'go'),
		       ('target', 'b.go', 'function', 'Target', 'x', 7, 8, 'go');
		INSERT INTO chunk_refs (chunk_id, ref_type, ref_name, ref_base_name, ref_target_id)
		VALUES ('caller', 'calls', 'Target', 'Target', 'target');
	`); err != nil {
		t.Fatalf("seed legacy db: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	storage, err := NewSQLiteStorage(path, 0)
	if err != nil {
		t.Fatalf("opening an index without the receiver column must succeed: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()
	ctx := context.Background()

	out, err := storage.GetRefs(ctx, "caller")
	if err != nil {
		t.Fatalf("GetRefs on the old index: %v", err)
	}
	if len(out) != 1 || out[0].RefName != "Target" || out[0].RefTargetID != "target" || out[0].Receiver != "" {
		t.Fatalf("GetRefs on the old index = %+v, want the stored edge to Target with no receiver", out)
	}
	if edges, err := storage.GetRefsByName(ctx, "Caller"); err != nil || len(edges) != 1 {
		t.Fatalf("GetRefsByName on the old index = %+v, %v; want the stored edge", edges, err)
	}

	if err := storage.StoreRefs(ctx, []ChunkRef{
		{ChunkID: "caller", RefType: RefCallsByName, RefName: "Flush", Receiver: "w"},
	}); err != nil {
		t.Fatalf("StoreRefs calls_by_name on the upgraded index: %v", err)
	}
	out, err = storage.GetRefs(ctx, "caller")
	if err != nil {
		t.Fatalf("GetRefs after upgrade: %v", err)
	}
	found := false
	for _, r := range out {
		if r.RefType == RefCallsByName && r.RefName == "Flush" && r.Receiver == "w" {
			found = true
		}
	}
	if !found {
		t.Errorf("GetRefs after upgrade = %+v, want the calls_by_name row with receiver w", out)
	}
}

// TestResolveRefs_ClearsLinkedCallsByName defends the resolve-time clear, the
// second line behind storeRefsSQL dropping the link: a row that reaches the
// table linked some other way, such as a hand-edited or future writer, must
// lose its link on the next resolve rather than stand as a resolved caller.
func TestResolveRefs_ClearsLinkedCallsByName(t *testing.T) {
	storage, err := NewSQLiteStorage(filepath.Join(t.TempDir(), "refs.db"), 4)
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()
	ctx := context.Background()
	for _, c := range callsByNameChunks {
		if err := storage.Create(ctx, c, []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("Create %s: %v", c.ID, err)
		}
	}
	if _, err := storage.db.Exec(`
		INSERT INTO chunk_refs (chunk_id, ref_type, ref_name, ref_base_name, ref_target_id, receiver)
		VALUES ('run', 'calls_by_name', 'Save', 'Save', 'save', 's.store')
	`); err != nil {
		t.Fatalf("seed linked row: %v", err)
	}
	if err := storage.ResolveRefs(ctx); err != nil {
		t.Fatalf("ResolveRefs: %v", err)
	}
	if got, err := storage.GetCallers(ctx, "save"); err != nil || len(got) != 0 {
		t.Errorf("GetCallers(save) after resolve = %+v, %v; want none", got, err)
	}
}
