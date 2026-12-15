package semantic

import (
	"context"
	"path/filepath"
	"testing"
)

// assertNameMatches defends Epic 28.2 T5's read side. `callers Save` lists the
// receiver calls named Save apart from its resolved callers, so the store has
// to hand them back by method name, each with the calling chunk's location and
// the receiver text, and nothing else: a resolved calls edge is not a name
// match, and a receiver call to another method is not one for Save.
func assertNameMatches(t *testing.T, rs RefStorage) {
	t.Helper()
	ctx := context.Background()

	if err := rs.StoreRefs(ctx, append([]ChunkRef{
		{ChunkID: "helper", RefType: RefCallsByName, RefName: "Flush", Receiver: "w"},
		{ChunkID: "run", RefType: RefCalls, RefName: "Save"},
	}, callsByNameRefs...)); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}
	if err := rs.ResolveRefs(ctx); err != nil {
		t.Fatalf("ResolveRefs: %v", err)
	}

	got, err := rs.GetNameMatchesByName(ctx, "Save")
	if err != nil {
		t.Fatalf("GetNameMatchesByName: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("GetNameMatchesByName(Save) = %+v, want exactly the one receiver call", got)
	}
	m := got[0]
	if m.RefType != RefCallsByName || m.RefName != "Save" || m.Receiver != "s.store" {
		t.Errorf("name match = %+v, want calls_by_name Save through s.store", m)
	}
	if m.FilePath != "a.go" || m.Name != "Run" || m.StartLine != 1 {
		t.Errorf("name match location = %s:%d %s, want the caller a.go:1 Run", m.FilePath, m.StartLine, m.Name)
	}
	if m.Resolved() {
		t.Errorf("name match reads as resolved (target %q)", m.RefTargetID)
	}

	if none, err := rs.GetNameMatchesByName(ctx, "Helper"); err != nil || len(none) != 0 {
		t.Errorf("GetNameMatchesByName(Helper) = %+v, %v; a resolved calls edge is not a name match", none, err)
	}
}

func TestSQLiteStorage_GetNameMatchesByName(t *testing.T) {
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
	assertNameMatches(t, storage)
}

func TestLexicalIndex_GetNameMatchesByName(t *testing.T) {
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
	assertNameMatches(t, idx)
}

// TestQdrantStorage_GetNameMatchesByName: the Qdrant path serves name matches
// from its parallel sqlite index, like every other reference query.
func TestQdrantStorage_GetNameMatchesByName(t *testing.T) {
	storage, _ := newFakeQdrantStorage(t, "name_matches", 4)
	for _, c := range callsByNameChunks {
		if err := storage.Create(context.Background(), c, []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("Create %s: %v", c.ID, err)
		}
	}
	assertNameMatches(t, storage)
}

// TestGetNameMatchesByName_ClosedStorage: a closed store errors rather than
// answering "no name matches".
func TestGetNameMatchesByName_ClosedStorage(t *testing.T) {
	storage, err := NewSQLiteStorage(filepath.Join(t.TempDir(), "refs.db"), 4)
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	if err := storage.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := storage.GetNameMatchesByName(context.Background(), "Save"); err != ErrStorageClosed {
		t.Errorf("closed SQLiteStorage error = %v, want ErrStorageClosed", err)
	}

	idx, err := NewLexicalIndex(":memory:", 4)
	if err != nil {
		t.Fatalf("NewLexicalIndex: %v", err)
	}
	if err := idx.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := idx.GetNameMatchesByName(context.Background(), "Save"); err != ErrStorageClosed {
		t.Errorf("closed LexicalIndex error = %v, want ErrStorageClosed", err)
	}
}
