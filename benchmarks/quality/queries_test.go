package quality

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/benchmarks"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// Defends the label set itself: every label must name exactly one chunk in an
// index of the pinned corpus. A label naming none scores as a miss forever; a
// label naming two scores whichever one ranks first. Either way the quality
// numbers would measure the labels, not search.
func TestLabelsResolveToOneChunk(t *testing.T) {
	set, err := LoadQueries(QueriesFile)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	repo, err := RepoRoot(ctx, ".")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "corpus")
	remove, err := Checkout(ctx, repo, CorpusCommit, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := remove(); err != nil {
			t.Errorf("remove the corpus worktree: %v", err)
		}
	})
	chunks, err := Index(ctx, dir, filepath.Join(t.TempDir(), "semantic.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range CheckLabels(set, chunks) {
		t.Error(p)
	}
}

// Defends CheckLabels against passing a label it should reject: one that
// names no chunk, one whose file, symbol or line is off by one field, and one
// that names two chunks.
func TestCheckLabelsReportsZeroAndManyChunks(t *testing.T) {
	chunks := []semantic.Chunk{
		{FilePath: "a.go", Name: "Foo", StartLine: 10},
		{FilePath: "a.go", Name: "Bar", StartLine: 20},
		{FilePath: "b.go", Name: "Dup", StartLine: 5},
		{FilePath: "b.go", Name: "Dup", StartLine: 5},
	}
	row := func(id string, l Label) Row {
		l.Grade = GradeAnswer
		return Row{ID: id, Kind: KindName, Queries: []string{id}, Labels: []Label{l}}
	}
	set := &QuerySet{Queries: []Row{
		row("ok", Label{File: "a.go", Symbol: "Foo", Line: 10}),
		row("wrong-file", Label{File: "b.go", Symbol: "Foo", Line: 10}),
		row("wrong-symbol", Label{File: "a.go", Symbol: "Baz", Line: 10}),
		row("wrong-line", Label{File: "a.go", Symbol: "Foo", Line: 11}),
		row("dup", Label{File: "b.go", Symbol: "Dup", Line: 5}),
	}}
	got := CheckLabels(set, chunks)
	want := []string{
		"wrong-file: label b.go:10 Foo names no chunk",
		"wrong-symbol: label a.go:10 Baz names no chunk",
		"wrong-line: label a.go:11 Foo names no chunk",
		"dup: label b.go:5 Dup names 2 chunks",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("problems:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Defends the mix the epic asks for: about 40 rows, every kind present, and
// some multi-query rows, so a scorer has each case to score.
func TestQuerySetMix(t *testing.T) {
	set, err := LoadQueries(QueriesFile)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(set.Queries); n < 35 || n > 50 {
		t.Errorf("%d rows, want about 40", n)
	}
	kinds := map[string]int{}
	multi := 0
	for _, r := range set.Queries {
		kinds[r.Kind]++
		if len(r.Queries) > 1 {
			multi++
		}
	}
	for _, k := range []string{KindConcept, KindName, KindDoc} {
		if kinds[k] < 5 {
			t.Errorf("%d %s rows, want at least 5", kinds[k], k)
		}
	}
	if multi < 3 {
		t.Errorf("%d multi-query rows, want at least 3", multi)
	}
}

// Defends LoadQueries against accepting a row the scorer would mis-score: a
// misspelt key, an empty or blank query list, a grade outside 1-2, a row with
// no answer, a duplicate label or id, or a path outside the corpus.
func TestLoadQueriesRejectsMalformedRows(t *testing.T) {
	const good = `{id: r, kind: concept, queries: [q], labels: [{file: a.go, symbol: F, line: 1, grade: 2}]}`
	cases := map[string]string{
		"unknown field":   `{id: r, kind: concept, queries: [q], labels: [{file: a.go, symbol: F, line: 1, grade: 2, gade: 1}]}`,
		"bad kind":        `{id: r, kind: vibes, queries: [q], labels: [{file: a.go, symbol: F, line: 1, grade: 2}]}`,
		"no queries":      `{id: r, kind: concept, queries: [], labels: [{file: a.go, symbol: F, line: 1, grade: 2}]}`,
		"blank query":     `{id: r, kind: concept, queries: [" "], labels: [{file: a.go, symbol: F, line: 1, grade: 2}]}`,
		"no labels":       `{id: r, kind: concept, queries: [q], labels: []}`,
		"grade 3":         `{id: r, kind: concept, queries: [q], labels: [{file: a.go, symbol: F, line: 1, grade: 3}]}`,
		"grade 0":         `{id: r, kind: concept, queries: [q], labels: [{file: a.go, symbol: F, line: 1}]}`,
		"no answer":       `{id: r, kind: concept, queries: [q], labels: [{file: a.go, symbol: F, line: 1, grade: 1}]}`,
		"no line":         `{id: r, kind: concept, queries: [q], labels: [{file: a.go, symbol: F, grade: 2}]}`,
		"no symbol":       `{id: r, kind: concept, queries: [q], labels: [{file: a.go, line: 1, grade: 2}]}`,
		"absolute path":   `{id: r, kind: concept, queries: [q], labels: [{file: /a.go, symbol: F, line: 1, grade: 2}]}`,
		"escaping path":   `{id: r, kind: concept, queries: [q], labels: [{file: ../a.go, symbol: F, line: 1, grade: 2}]}`,
		"duplicate label": `{id: r, kind: concept, queries: [q], labels: [{file: a.go, symbol: F, line: 1, grade: 2}, {file: a.go, symbol: F, line: 1, grade: 1}]}`,
		"no id":           `{kind: concept, queries: [q], labels: [{file: a.go, symbol: F, line: 1, grade: 2}]}`,
	}
	write := func(rows ...string) string {
		p := filepath.Join(t.TempDir(), "q.yaml")
		if err := os.WriteFile(p, []byte("queries:\n  - "+strings.Join(rows, "\n  - ")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if _, err := LoadQueries(write(good)); err != nil {
		t.Fatalf("good row rejected: %v", err)
	}
	for name, bad := range cases {
		if _, err := LoadQueries(write(good, strings.Replace(bad, "id: r,", "id: s,", 1))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := LoadQueries(write(good, good)); err == nil {
		t.Error("duplicate id: accepted")
	}
	p := filepath.Join(t.TempDir(), "empty.yaml")
	if err := os.WriteFile(p, []byte("queries: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadQueries(p); err == nil {
		t.Error("empty set: accepted")
	}
}

// Defends against a shallow clone passing as a smaller corpus: a repository
// without the pinned commit is an error that says how to fetch it.
func TestCheckoutFailsWithoutTheCommit(t *testing.T) {
	ctx := context.Background()
	repo, err := RepoRoot(ctx, ".")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "corpus")
	_, err = Checkout(ctx, repo, strings.Repeat("0", 40), dir)
	if err == nil || !strings.Contains(err.Error(), "fetch the full history") {
		t.Fatalf("err = %v, want one that says to fetch the full history", err)
	}
	if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
		t.Errorf("a failed checkout left %s behind", dir)
	}
}

// Defends against an empty corpus passing as the pin: an index that stored
// nothing is an error, not a set of labels that all name no chunk.
func TestIndexFailsOnEmptyCorpus(t *testing.T) {
	root := t.TempDir()
	_, err := Index(context.Background(), root, filepath.Join(t.TempDir(), "index.db"))
	if err == nil || !strings.Contains(err.Error(), "stored no chunks") {
		t.Fatalf("err = %v, want one that says the index stored no chunks", err)
	}
}

// refusingEmbedder embeds like the local stand-in but fails any text holding
// refuse, so the indexer skips the file that text came from whatever the
// file's mode or the user running the test.
type refusingEmbedder struct {
	embedder
	refuse string
}

func (e refusingEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if strings.Contains(text, e.refuse) {
		return nil, fmt.Errorf("refused %q", e.refuse)
	}
	return e.embedder.Embed(ctx, text)
}

func (e refusingEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v, err := e.Embed(ctx, t)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// Defends against a corpus smaller than the pin passing as the pin: a file
// the indexer skipped fails the index rather than dropping its chunks.
func TestIndexFailsWhenAFileIsSkipped(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.go"), []byte("package a\n\nfunc B() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	emb := refusingEmbedder{embedder{benchmarks.HashEmbedder{Dims: 64}}, "func B()"}
	chunks, err := IndexWithEmbedder(context.Background(), root, filepath.Join(t.TempDir(), "index.db"), emb)
	if err == nil || !strings.Contains(err.Error(), "skipped 1 files") || !strings.Contains(err.Error(), "b.go") {
		t.Fatalf("err = %v, want one that says the index skipped 1 files and names b.go", err)
	}
	if chunks != nil {
		t.Errorf("chunks = %+v, want none from an index that skipped a file", chunks)
	}
}

// Defends the label key: chunk paths come back relative to the corpus root,
// given as a relative path, and the embedder names its model and dimensions.
func TestIndexReturnsCorpusRelativePaths(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "a.go"), []byte("package pkg\n\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(wd, root)
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := Index(context.Background(), rel, filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	got := Resolve(chunks, Label{File: "pkg/a.go", Symbol: "A", Line: 3})
	if len(got) != 1 {
		t.Fatalf("pkg/a.go:3 A resolves to %d chunks in %+v, want 1", len(got), chunks)
	}
	if e := (embedder{benchmarks.HashEmbedder{Dims: 64}}); e.Model() != "hash-64" || e.Dimensions() != 64 {
		t.Errorf("embedder = %s/%d, want hash-64/64", e.Model(), e.Dimensions())
	}
}
