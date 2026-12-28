package semantic

import (
	"context"
	"database/sql"
	"testing"
)

func seedLexicalRefs(t *testing.T) (*LexicalIndex, RefStorage) {
	t.Helper()

	idx, err := NewLexicalIndex(":memory:", 4)
	if err != nil {
		t.Fatalf("NewLexicalIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	ctx := context.Background()
	if err := idx.IndexBatch(ctx, []Chunk{
		{ID: "caller", FilePath: "a.go", Type: ChunkFunction, Name: "Caller", Content: "x", StartLine: 10, EndLine: 12, Language: "go"},
		{ID: "target", FilePath: "b.go", Type: ChunkFunction, Name: "Target", Content: "x", StartLine: 5, EndLine: 6, Language: "go"},
	}); err != nil {
		t.Fatalf("IndexBatch: %v", err)
	}

	rs := RefStorage(idx)
	if err := rs.StoreRefs(ctx, []ChunkRef{
		{ChunkID: "caller", RefType: RefCalls, RefName: "pkg.Target"},
		{ChunkID: "caller", RefType: RefImports, RefName: "fmt"},
	}); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}
	if err := rs.ResolveRefs(ctx); err != nil {
		t.Fatalf("ResolveRefs: %v", err)
	}
	return idx, rs
}

func TestLexicalIndex_GetRefsByName(t *testing.T) {
	_, rs := seedLexicalRefs(t)

	edges, err := rs.GetRefsByName(context.Background(), "Caller")
	if err != nil {
		t.Fatalf("GetRefsByName: %v", err)
	}
	if len(edges) != 2 {
		t.Fatalf("GetRefsByName(Caller) = %d edges, want 2: %+v", len(edges), edges)
	}

	byName := map[string]RefEdge{}
	for _, e := range edges {
		byName[e.RefName] = e
	}

	target, ok := byName["pkg.Target"]
	if !ok {
		t.Fatalf("missing edge for pkg.Target: %+v", edges)
	}
	if !target.Resolved() || target.FilePath != "b.go" || target.StartLine != 5 {
		t.Errorf("pkg.Target edge = %+v, want resolved at b.go:5", target)
	}

	// An import points outside the index and stays unresolved.
	imp, ok := byName["fmt"]
	if !ok {
		t.Fatalf("missing edge for fmt: %+v", edges)
	}
	if imp.Resolved() {
		t.Errorf("fmt should be unresolved, got %+v", imp)
	}
}

func TestLexicalIndex_DeleteRefsByChunk(t *testing.T) {
	_, rs := seedLexicalRefs(t)
	ctx := context.Background()

	if err := rs.DeleteRefsByChunk(ctx, "caller"); err != nil {
		t.Fatalf("DeleteRefsByChunk: %v", err)
	}

	refs, err := rs.GetRefs(ctx, "caller")
	if err != nil {
		t.Fatalf("GetRefs: %v", err)
	}
	if len(refs) != 0 {
		t.Errorf("GetRefs after delete = %+v, want none", refs)
	}
}

// TestLexicalIndex_MigrateDomainColumn defends Qdrant sidecars written before
// they stored domains: the additive migration keeps their rows, leaves the
// stored domain NULL for a primary-storage backfill, and is safe to run again.
func TestLexicalIndex_MigrateDomainColumn(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open legacy sidecar: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE chunks (id TEXT PRIMARY KEY); INSERT INTO chunks (id) VALUES ('legacy')`); err != nil {
		t.Fatalf("create legacy sidecar: %v", err)
	}

	idx := &LexicalIndex{db: db}
	if err := idx.migrateDomainColumn(); err != nil {
		t.Fatalf("migrateDomainColumn: %v", err)
	}
	if err := idx.migrateDomainColumn(); err != nil {
		t.Fatalf("migrateDomainColumn second run: %v", err)
	}
	var domain sql.NullString
	if err := db.QueryRow(`SELECT domain FROM chunks WHERE id = 'legacy'`).Scan(&domain); err != nil {
		t.Fatalf("read migrated domain: %v", err)
	}
	if domain.Valid {
		t.Errorf("legacy domain = %q, want NULL until the Qdrant payload backfill", domain.String)
	}

	t.Run("schema inspection failure", func(t *testing.T) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		idx := &LexicalIndex{db: db}
		if err := idx.migrateDomainColumn(); err == nil {
			t.Error("migrateDomainColumn on a closed database succeeded")
		}
	})
	t.Run("add column failure", func(t *testing.T) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if _, err := db.Exec(`CREATE VIEW chunks AS SELECT 'legacy' AS id`); err != nil {
			t.Fatal(err)
		}
		idx := &LexicalIndex{db: db}
		if err := idx.migrateDomainColumn(); err == nil {
			t.Error("migrateDomainColumn succeeded when ALTER TABLE failed")
		}
	})
}

// TestLexicalIndex_OpenLegacyDatabase defends the constructor wiring for the
// domain migration: a pre-domain sidecar must gain the column during open and
// its genuinely absent domain must read as the legacy default, code.
func TestLexicalIndex_OpenLegacyDatabase(t *testing.T) {
	dbPath := t.TempDir() + "/legacy.db"
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy sidecar: %v", err)
	}
	_, err = db.Exec(`
		CREATE TABLE chunks (
			rowid INTEGER PRIMARY KEY AUTOINCREMENT,
			id TEXT UNIQUE NOT NULL,
			file_path TEXT NOT NULL,
			type TEXT NOT NULL,
			name TEXT,
			sym TEXT,
			signature TEXT,
			content TEXT,
			start_line INTEGER,
			end_line INTEGER,
			language TEXT
		);
		INSERT INTO chunks (id, file_path, type, name, sym, signature, content, start_line, end_line, language)
		VALUES ('legacy', 'a.go', 'function', 'Legacy', 'legacy-sym', '', 'body', 1, 2, 'go');
	`)
	if err != nil {
		_ = db.Close()
		t.Fatalf("create legacy sidecar: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy sidecar: %v", err)
	}

	idx, err := NewLexicalIndex(dbPath, 4)
	if err != nil {
		t.Fatalf("NewLexicalIndex on a pre-domain sidecar: %v", err)
	}
	t.Cleanup(func() {
		if err := idx.Close(); err != nil {
			t.Errorf("close index: %v", err)
		}
	})
	var columns int
	if err := idx.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('chunks') WHERE name = 'domain'`).Scan(&columns); err != nil {
		t.Fatalf("inspect migrated schema: %v", err)
	}
	if columns != 1 {
		t.Fatalf("domain column count = %d, want 1", columns)
	}
	chunks, err := idx.GetChunksBySym(context.Background(), "legacy-sym")
	if err != nil {
		t.Fatalf("GetChunksBySym after upgrade: %v", err)
	}
	if len(chunks) != 1 || chunks[0].Domain != "code" {
		t.Errorf("GetChunksBySym = %+v, want the legacy chunk with domain code", chunks)
	}
}

func TestLexicalIndex_RefsRejectedAfterClose(t *testing.T) {
	idx, rs := seedLexicalRefs(t)
	ctx := context.Background()

	if err := idx.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := rs.StoreRefs(ctx, []ChunkRef{{ChunkID: "caller", RefType: RefCalls, RefName: "X"}}); err == nil {
		t.Error("StoreRefs on a closed index should fail")
	}
	if _, err := rs.GetCallersByName(ctx, "Target"); err == nil {
		t.Error("GetCallersByName on a closed index should fail")
	}
	if err := rs.ResolveRefs(ctx); err == nil {
		t.Error("ResolveRefs on a closed index should fail")
	}
}
