package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

type fixtureChunk struct {
	id        string
	path      string
	name      string
	signature string
	start     int
	end       int
	language  string
}

func (c fixtureChunk) chunk() semantic.ChunkWithEmbedding {
	return semantic.ChunkWithEmbedding{Chunk: semantic.Chunk{
		ID: c.id, FilePath: c.path, Type: semantic.ChunkFunction, Name: c.name,
		Signature: c.signature, Content: "body", StartLine: c.start, EndLine: c.end,
		Language: c.language,
	}, Embedding: []float32{0.1}}
}

func writeIndex(t *testing.T, chunks []fixtureChunk, refs []semantic.ChunkRef, resolve bool) string {
	t.Helper()
	dir := t.TempDir()
	storage, err := semantic.NewSQLiteStorage(filepath.Join(dir, "semantic.db"), 1)
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	ctx := context.Background()
	batch := make([]semantic.ChunkWithEmbedding, len(chunks))
	for i, chunk := range chunks {
		batch[i] = chunk.chunk()
	}
	if err := storage.CreateBatch(ctx, batch); err != nil {
		t.Fatalf("CreateBatch: %v", err)
	}
	if err := storage.StoreRefs(ctx, refs); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}
	if resolve {
		if err := storage.ResolveRefs(ctx); err != nil {
			t.Fatalf("ResolveRefs: %v", err)
		}
	}
	if err := storage.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return dir
}

func auditFixture(t *testing.T, oldDir, newDir, language, query string) QueryReport {
	t.Helper()
	report, err := runAudit(context.Background(), oldDir, newDir, QuerySet{
		Version: querySetVersion,
		Languages: []LanguageQueries{{
			Language: language,
			Queries:  []string{query},
		}},
	})
	if err != nil {
		t.Fatalf("runAudit: %v", err)
	}
	if len(report.Languages) != 1 || len(report.Languages[0].Queries) != 1 {
		t.Fatalf("report shape = %+v, want one query", report)
	}
	return report.Languages[0].Queries[0]
}

// Defends the central audit invariant: an added edge cannot cancel a different
// lost edge, even when the old and new resolved-reference totals are equal.
func TestAuditFlagsLossOffsetByGain(t *testing.T) {
	oldDir := writeIndex(t, []fixtureChunk{
		{id: "old-caller-id", path: "a.go", name: "Caller", signature: "func Caller()", start: 10, end: 20, language: "go"},
		{id: "old-target-id", path: "lost.go", name: "Lost", start: 1, end: 2, language: "go"},
	}, []semantic.ChunkRef{{ChunkID: "old-caller-id", RefType: semantic.RefCalls, RefName: "pkg.Lost"}}, true)
	newDir := writeIndex(t, []fixtureChunk{
		{id: "new-caller-id", path: "a.go", name: "Caller", signature: "func Caller() changed", start: 30, end: 40, language: "go"},
		{id: "new-target-id", path: "gain.go", name: "Gain", start: 3, end: 4, language: "go"},
	}, []semantic.ChunkRef{{ChunkID: "new-caller-id", RefType: semantic.RefCalls, RefName: "pkg.Gain"}}, true)

	got := auditFixture(t, oldDir, newDir, "go", "Caller")
	if got.New.Counts.RefsResolved != 1 || got.Old.Counts.RefsResolved != 1 {
		t.Fatalf("resolved counts old/new = %d/%d, want 1/1", got.Old.Counts.RefsResolved, got.New.Counts.RefsResolved)
	}
	if len(got.Lost) != 1 || got.Lost[0].Target.Name != "Lost" || got.Lost[0].Target.Path != "lost.go" {
		t.Errorf("lost edges = %+v, want the logical Lost edge", got.Lost)
	}
	if len(got.Gained) != 1 || got.Gained[0].Target.Name != "Gain" {
		t.Errorf("gained edges = %+v, want the logical Gain edge", got.Gained)
	}
	if len(got.BecameUnresolved) != 0 {
		t.Errorf("resolved-to-unresolved = %+v, want none", got.BecameUnresolved)
	}
	if got.Old.Refs[0].Source.ChunkID != "old-caller-id" || got.New.Refs[0].Source.ChunkID != "new-caller-id" {
		t.Errorf("chunk IDs were not kept as diagnostics: old=%+v new=%+v", got.Old.Refs[0], got.New.Refs[0])
	}
}

// Defends the callers side of the audit independently of refs: raw caller
// counts stay equal while a lost caller and a different gained caller are named.
func TestAuditFlagsLostCallerOffsetByGain(t *testing.T) {
	oldDir := writeIndex(t, []fixtureChunk{
		{id: "target", path: "target.go", name: "Target", language: "go"},
		{id: "lost", path: "lost.go", name: "LostCaller", language: "go"},
	}, []semantic.ChunkRef{{ChunkID: "lost", RefType: semantic.RefCalls, RefName: "Target"}}, true)
	newDir := writeIndex(t, []fixtureChunk{
		{id: "target", path: "target.go", name: "Target", language: "go"},
		{id: "gain", path: "gain.go", name: "GainedCaller", language: "go"},
	}, []semantic.ChunkRef{{ChunkID: "gain", RefType: semantic.RefCalls, RefName: "Target"}}, true)

	got := auditFixture(t, oldDir, newDir, "go", "Target")
	if got.Old.Counts.Callers != 1 || got.New.Counts.Callers != 1 {
		t.Errorf("caller counts old/new = %d/%d, want 1/1", got.Old.Counts.Callers, got.New.Counts.Callers)
	}
	if len(got.Old.RawCallers) != 1 || len(got.Old.Callers) != 1 || got.Old.Callers[0].Source.Name != "LostCaller" {
		t.Errorf("old caller capture = %+v, want the raw logical LostCaller", got.Old)
	}
	if len(got.LostCallers) != 1 || got.LostCallers[0].Source.Name != "LostCaller" || len(got.GainedCallers) != 1 || got.GainedCallers[0].Source.Name != "GainedCaller" {
		t.Errorf("caller diff lost/gained = %+v/%+v", got.LostCallers, got.GainedCallers)
	}
}

// Defends resolved-to-unresolved detection: retaining the written reference is
// not retaining its resolved edge, and a zero resolved count must be visible.
func TestAuditFlagsResolvedToUnresolved(t *testing.T) {
	oldDir := writeIndex(t, []fixtureChunk{
		{id: "caller", path: "a.go", name: "Caller", language: "go"},
		{id: "target", path: "target.go", name: "Target", language: "go"},
	}, []semantic.ChunkRef{{ChunkID: "caller", RefType: semantic.RefCalls, RefName: "Target"}}, true)
	newDir := writeIndex(t, []fixtureChunk{
		{id: "caller", path: "a.go", name: "Caller", language: "go"},
	}, []semantic.ChunkRef{{ChunkID: "caller", RefType: semantic.RefCalls, RefName: "Target"}}, false)

	got := auditFixture(t, oldDir, newDir, "go", "Caller")
	if len(got.BecameUnresolved) != 1 || got.BecameUnresolved[0].Target.Name != "Target" {
		t.Errorf("resolved-to-unresolved = %+v, want the old Target edge", got.BecameUnresolved)
	}
	if len(got.Lost) != 0 {
		t.Errorf("lost = %+v, want the disappearance classified as unresolved", got.Lost)
	}
	if got.New.Counts.RefsTotal != 1 || got.New.Counts.RefsResolved != 0 {
		t.Errorf("new refs total/resolved = %d/%d, want 1/0", got.New.Counts.RefsTotal, got.New.Counts.RefsResolved)
	}
}

// Defends pre-deduplication evidence: duplicate raw rows collapse to one
// logical edge but retain their occurrence count and every raw diagnostic.
func TestAuditCountsDuplicateOccurrences(t *testing.T) {
	chunks := []fixtureChunk{
		{id: "caller", path: "a.go", name: "Caller", language: "go"},
		{id: "target", path: "target.go", name: "Target", language: "go"},
	}
	refs := []semantic.ChunkRef{
		{ChunkID: "caller", RefType: semantic.RefCalls, RefName: "Target"},
		{ChunkID: "caller", RefType: semantic.RefCalls, RefName: "Target"},
	}
	oldDir := writeIndex(t, chunks, refs, true)
	newDir := writeIndex(t, chunks, refs, true)

	got := auditFixture(t, oldDir, newDir, "go", "Caller")
	if len(got.Old.RawRefs) != 2 || got.Old.Counts.RefsTotal != 2 || got.Old.Counts.RefsResolved != 2 {
		t.Errorf("raw refs/counts = %d/%d/%d, want 2/2/2", len(got.Old.RawRefs), got.Old.Counts.RefsTotal, got.Old.Counts.RefsResolved)
	}
	if len(got.Old.Refs) != 1 || got.Old.Refs[0].Occurrences != 2 {
		t.Fatalf("logical refs = %+v, want one edge with two occurrences", got.Old.Refs)
	}
	if len(got.Old.Refs[0].Diagnostics) != 2 {
		t.Errorf("diagnostics = %+v, want both duplicate rows", got.Old.Refs[0].Diagnostics)
	}
}

// Defends repository-relative identity on real indexes: old and new checkouts
// have different absolute roots, and LastIndex.Root is what removes them.
func TestAuditNormalizesAbsolutePathsFromDifferentRoots(t *testing.T) {
	oldDir := writeIndex(t, []fixtureChunk{
		{id: "caller", path: "/old/corpus/a.go", name: "Caller", language: "go"},
		{id: "target", path: "/old/corpus/target.go", name: "Target", language: "go"},
	}, []semantic.ChunkRef{{ChunkID: "caller", RefType: semantic.RefCalls, RefName: "Target"}}, true)
	newDir := writeIndex(t, []fixtureChunk{
		{id: "caller", path: "/new/corpus/a.go", name: "Caller", language: "go"},
		{id: "target", path: "/new/corpus/target.go", name: "Target", language: "go"},
	}, []semantic.ChunkRef{{ChunkID: "caller", RefType: semantic.RefCalls, RefName: "Target"}}, true)
	for dir, root := range map[string]string{oldDir: "/old/corpus", newDir: "/new/corpus"} {
		storage, err := semantic.NewSQLiteStorage(filepath.Join(dir, "semantic.db"), 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := storage.SetLastIndex(context.Background(), semantic.LastIndex{Root: root}); err != nil {
			t.Fatal(err)
		}
		if err := storage.Close(); err != nil {
			t.Fatal(err)
		}
	}

	got := auditFixture(t, oldDir, newDir, "go", "Caller")
	if len(got.Lost) != 0 || len(got.Gained) != 0 || len(got.BecameUnresolved) != 0 {
		t.Errorf("checkout roots changed logical identity: lost=%+v gained=%+v unresolved=%+v", got.Lost, got.Gained, got.BecameUnresolved)
	}
	if got.Old.Refs[0].Source.Path != "a.go" || got.Old.Refs[0].Target.Path != "target.go" {
		t.Errorf("paths = %q -> %q, want repository-relative a.go -> target.go", got.Old.Refs[0].Source.Path, got.Old.Refs[0].Target.Path)
	}
}

// Defends deterministic old-index selection: duplicate occurrences do not
// inflate distinct callers, ranking ties break by name, and even samples are
// bytewise positions over every named chunk in the selected corpus language.
func TestSelectLanguageQueriesRanksAndSamplesDeterministically(t *testing.T) {
	dir := writeIndex(t, []fixtureChunk{
		{id: "popular", path: "popular.go", name: "Popular", language: "go"},
		{id: "other", path: "other.go", name: "Other", language: "go"},
		{id: "caller-b", path: "b.go", name: "Beta", language: "go"},
		{id: "caller-a", path: "a.go", name: "Alpha", language: "go"},
	}, []semantic.ChunkRef{
		{ChunkID: "caller-a", RefType: semantic.RefCalls, RefName: "Popular"},
		{ChunkID: "caller-a", RefType: semantic.RefCalls, RefName: "Popular"},
		{ChunkID: "caller-b", RefType: semantic.RefCalls, RefName: "Popular"},
		{ChunkID: "caller-b", RefType: semantic.RefCalls, RefName: "Other"},
	}, true)
	storage, err := openIndex(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := storage.Close(); err != nil {
			t.Error(err)
		}
	})

	got, err := selectLanguageQueries(context.Background(), storage, "go", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "Popular" {
		t.Errorf("ranked queries = %v, want only Popular with two distinct callers", got)
	}
	got, err = selectLanguageQueries(context.Background(), storage, "go", 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Alpha", "Other"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("even-position queries = %v, want %v", got, want)
	}
	if resolvedCalleeLimit != 20 || evenNameLimit != 20 {
		t.Errorf("selection limits = %d/%d, want 20/20", resolvedCalleeLimit, evenNameLimit)
	}
}

// Defends the ranking cut: when two resolved callees have the same number of
// distinct callers, the bytewise-first name wins regardless of map iteration.
func TestSelectLanguageQueriesBreaksCallerTiesByName(t *testing.T) {
	dir := writeIndex(t, []fixtureChunk{
		{id: "alpha-target", path: "alpha.go", name: "AlphaTarget", language: "go"},
		{id: "beta-target", path: "beta.go", name: "BetaTarget", language: "go"},
		{id: "caller-a", path: "caller-a.go", name: "CallerA", language: "go"},
		{id: "caller-b", path: "caller-b.go", name: "CallerB", language: "go"},
	}, []semantic.ChunkRef{
		{ChunkID: "caller-a", RefType: semantic.RefCalls, RefName: "AlphaTarget"},
		{ChunkID: "caller-b", RefType: semantic.RefCalls, RefName: "BetaTarget"},
	}, true)
	storage, err := openIndex(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := storage.Close(); err != nil {
			t.Error(err)
		}
	})

	got, err := selectLanguageQueries(context.Background(), storage, "go", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "AlphaTarget" {
		t.Errorf("one-callee tied selection = %v, want [AlphaTarget]", got)
	}
}

// Defends every secondary ordering key used by even-position sampling. These
// exact chunk IDs expose path and ID comparator inversions that a deduplicated
// list of names alone cannot detect.
func TestOrderNamedChunksBreaksNameTiesByPathAndID(t *testing.T) {
	chunks := []semantic.Chunk{
		{ID: "z-id", FilePath: "b.go", Name: "Same"},
		{ID: "b-id", FilePath: "a.go", Name: "Same"},
		{ID: "a-id", FilePath: "a.go", Name: "Same"},
	}
	orderNamedChunks(chunks)
	got := []string{chunks[0].ID, chunks[1].ID, chunks[2].ID}
	want := []string{"a-id", "b-id", "z-id"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ordered chunk IDs = %v, want %v", got, want)
		}
	}
}

// Defends against the per-query catalog reload (TD 30d32ceab3604222): every
// query used to list every chunk again, so N queries cost 2N full loads. The
// catalog must be built once per index however many queries and languages run.
func TestAuditLoadsChunkCatalogOncePerIndex(t *testing.T) {
	chunks := []fixtureChunk{
		{id: "caller", path: "a.go", name: "Caller", language: "go"},
		{id: "target", path: "target.go", name: "Target", language: "go"},
	}
	refs := []semantic.ChunkRef{{ChunkID: "caller", RefType: semantic.RefCalls, RefName: "Target"}}
	oldDir := writeIndex(t, chunks, refs, true)
	newDir := writeIndex(t, chunks, refs, true)

	loads := make(map[*semantic.SQLiteStorage]int)
	original := loadChunkCatalog
	t.Cleanup(func() { loadChunkCatalog = original })
	loadChunkCatalog = func(ctx context.Context, storage *semantic.SQLiteStorage) (map[string]semantic.Chunk, error) {
		loads[storage]++
		return original(ctx, storage)
	}

	report, err := runAudit(context.Background(), oldDir, newDir, QuerySet{
		Version: querySetVersion,
		Languages: []LanguageQueries{
			{Language: "go", Queries: []string{"Caller", "Target", "Missing"}},
			{Language: "python", Queries: []string{"Caller"}},
		},
	})
	if err != nil {
		t.Fatalf("runAudit: %v", err)
	}
	if got := len(report.Languages[0].Queries) + len(report.Languages[1].Queries); got != 4 {
		t.Fatalf("audited %d queries, want 4", got)
	}
	if len(loads) != 2 {
		t.Errorf("catalog loaded for %d indexes, want 2 (old and new)", len(loads))
	}
	for storage, n := range loads {
		if n != 1 {
			t.Errorf("catalog loaded %d times for index %p, want 1", n, storage)
		}
	}
}

// Defends the empty-answer distinction for a language with no edge chunker:
// the report says not indexed instead of presenting zero edges as evidence.
func TestAuditReportsNoEdgeLanguageNotIndexed(t *testing.T) {
	oldDir := writeIndex(t, []fixtureChunk{{id: "caller", path: "a.php", name: "Caller", language: "php"}}, nil, false)
	newDir := writeIndex(t, []fixtureChunk{{id: "caller", path: "a.php", name: "Caller", language: "php"}}, nil, false)

	report, err := runAudit(context.Background(), oldDir, newDir, QuerySet{
		Version: querySetVersion,
		Languages: []LanguageQueries{{
			Language: "php",
			Queries:  []string{"Caller"},
		}},
	})
	if err != nil {
		t.Fatalf("runAudit: %v", err)
	}
	if len(report.Languages) != 1 {
		t.Fatalf("languages = %+v, want one PHP row", report.Languages)
	}
	got := report.Languages[0]
	if got.Status != notIndexedForEdges {
		t.Errorf("status = %q, want %q", got.Status, notIndexedForEdges)
	}
	if len(got.Queries) != 0 {
		t.Errorf("queries = %+v, want no zero-edge proof rows", got.Queries)
	}
}
