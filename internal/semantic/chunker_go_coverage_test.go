package semantic

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// goChunkRows returns the stored chunks of one file, read back from the
// database rather than from the chunker, so a chunk the index path drops counts
// as missing.
func goChunkRows(t *testing.T, storage *SQLiteStorage, path string) []Chunk {
	t.Helper()
	chunks, err := storage.List(context.Background(), ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var got []Chunk
	for _, c := range chunks {
		if c.FilePath == path {
			got = append(got, c)
		}
	}
	return got
}

// goDeclChunks keeps the function, method and type chunks, the ones GoChunker
// emitted before Epic 59 T2, and drops the ChunkFile const, var and window
// chunks it added, so a test about declarations need not count the package
// clause.
func goDeclChunks(chunks []Chunk) []Chunk {
	var out []Chunk
	for _, c := range chunks {
		if c.Type != ChunkFile {
			out = append(out, c)
		}
	}
	return out
}

// isGoSourceChunks reports whether one file's stored chunks are exactly what a
// goSource(name) file chunks into since Epic 59 T2: the function name on line
// 3 and the window holding the package clause on line 1, which is named after
// the file.
func isGoSourceChunks(chunks []ChunkSummary, name string) bool {
	if len(chunks) != 2 {
		return false
	}
	var fn, window bool
	for _, c := range chunks {
		switch c.StartLine {
		case 3:
			fn = c.Name == name
		case 1:
			window = c.Name != name
		}
	}
	return fn && window
}

// TestGoChunker_TopLevelLinesAreIndexed defends Epic 59 T2: a search for a
// top-level var such as GlobalAXIOutput found nothing, because GoChunker
// emitted only functions, methods and types, and every package, import, const
// and var line of a Go file was in no stored chunk.
func TestGoChunker_TopLevelLinesAreIndexed(t *testing.T) {
	storage, mgr, dir := newRefsHarness(t)
	src := `// Package demo is a fixture.
package demo

import (
	"strings"
)

// X is the exported var.
var X = strings.ToUpper("x")

// Grouped constants are one chunk.
const (
	A = 1
	B = 2
)

// a stray comment no declaration owns

func F() {}

type T struct{}
`
	writeGoFile(t, dir, "demo.go", src)
	if _, err := mgr.Index(context.Background(), dir, IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}
	rows := goChunkRows(t, storage, filepath.Join(dir, "demo.go"))

	var x *Chunk
	for i := range rows {
		if rows[i].Name == "X" {
			x = &rows[i]
		}
	}
	if x == nil {
		t.Fatalf("no stored chunk named X; rows: %+v", rows)
	}
	if !strings.Contains(x.Content, "var X = strings.ToUpper") || !strings.Contains(x.Content, "// X is the exported var.") {
		t.Errorf("X chunk content = %q, want the declaration and its doc comment", x.Content)
	}
	if x.Type != ChunkFile || x.Signature != "var X" || x.Language != "go" {
		t.Errorf("X chunk = type %q signature %q language %q, want file, \"var X\", go", x.Type, x.Signature, x.Language)
	}

	var group *Chunk
	for i := range rows {
		if rows[i].Signature == "const A, B" {
			group = &rows[i]
		}
	}
	if group == nil {
		t.Fatalf("no stored chunk with signature \"const A, B\"; rows: %+v", rows)
	}
	if !strings.Contains(group.Content, "A = 1") || !strings.Contains(group.Content, "B = 2") || !strings.Contains(group.Content, "// Grouped constants") {
		t.Errorf("const group content = %q, want both specs and the doc comment in one chunk", group.Content)
	}

	assertEveryNonBlankLineCovered(t, src, rows)
	for _, c := range rows {
		if c.Language != "go" {
			t.Errorf("chunk %q (%d-%d) has language %q, want go", c.Name, c.StartLine, c.EndLine, c.Language)
		}
	}
}

// assertEveryNonBlankLineCovered fails for each non-blank source line that no
// stored chunk's line range holds.
func assertEveryNonBlankLineCovered(t *testing.T, src string, rows []Chunk) {
	t.Helper()
	for i, line := range strings.Split(src, "\n") {
		n := i + 1
		if strings.TrimSpace(line) == "" {
			continue
		}
		covered := false
		for _, c := range rows {
			if c.StartLine <= n && n <= c.EndLine {
				covered = true
				break
			}
		}
		if !covered {
			t.Errorf("line %d %q is in no stored chunk", n, line)
		}
	}
}

// TestGoChunker_FunctionsOnlyFileHasNoEmptyChunk defends the windowing step
// against storing a blank window: the blank lines between functions are no
// chunk, and a file of functions gains only its package clause window.
func TestGoChunker_FunctionsOnlyFileHasNoEmptyChunk(t *testing.T) {
	src := "package demo\n\nfunc A() {}\n\n\n\nfunc B() {}\n\n"
	chunks, err := NewGoChunker().Chunk("/x/demo.go", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	var windows int
	for _, c := range chunks {
		if strings.TrimSpace(c.Content) == "" {
			t.Errorf("empty chunk %+v", c)
		}
		if c.Type == ChunkFile {
			windows++
			if c.StartLine != 1 || strings.TrimSpace(c.Content) != "package demo" {
				t.Errorf("window %d-%d %q, want only the package clause from line 1", c.StartLine, c.EndLine, c.Content)
			}
		}
	}
	if windows != 1 || len(chunks) != 3 {
		t.Errorf("got %d chunks with %d windows, want A, B and one package window: %+v", len(chunks), windows, chunks)
	}
	assertEveryNonBlankLineCovered(t, src, chunks)
}

// goEdge is one stored edge named by its endpoints rather than chunk ids, so
// the comparison does not depend on how the chunks are numbered.
type goEdge struct {
	Caller, Type, Name, Target string
}

// TestGoChunker_TopLevelChunksAddNoEdges defends ExtractRefs against the new
// const, var and window chunks: a `var x = f()` must not write a calls edge, a
// `var y os.File` no uses_type edge, the import edges must stay on the first
// function, method or type chunk rather than the package clause window, and a
// call to a func-typed var must stay unresolved. The want list is the edge rows
// the chunker before Epic 59 T2 wrote for this fixture.
func TestGoChunker_TopLevelChunksAddNoEdges(t *testing.T) {
	storage, mgr, dir := newRefsHarness(t)
	writeGoFile(t, dir, "edges.go", `package demo

import (
	"fmt"
	"os"
)

var x = f()

var y os.File

var handler = func() { fmt.Println("h") }

func f() int {
	fmt.Println("f")
	return 1
}

func g() {
	f()
	handler()
}
`)
	ctx := context.Background()
	if _, err := mgr.Index(ctx, dir, IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}
	rows, err := storage.db.QueryContext(ctx, `
		SELECT caller.name, r.ref_type, r.ref_name, COALESCE(target.name, '')
		FROM chunk_refs r
		JOIN chunks caller ON caller.id = r.chunk_id
		LEFT JOIN chunks target ON target.id = r.ref_target_id
		ORDER BY caller.name, r.ref_type, r.ref_name`)
	if err != nil {
		t.Fatalf("query edges: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var got []goEdge
	for rows.Next() {
		var e goEdge
		if err := rows.Scan(&e.Caller, &e.Type, &e.Name, &e.Target); err != nil {
			t.Fatal(err)
		}
		got = append(got, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	want := []goEdge{
		{"f", "calls", "fmt.Println", ""},
		{"f", "imports", "fmt", ""},
		{"f", "imports", "os", ""},
		{"f", "uses_type", "fmt.Println", ""},
		{"g", "calls", "f", "f"},
		{"g", "calls", "handler", ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("edges =\n%+v\nwant (the old chunker's)\n%+v", got, want)
	}
}

// TestGoChunker_LineDirectiveKeepsPhysicalLines defends the window pass, which
// reads chunk line ranges as physical lines, against a //line directive. With
// fset.Position the var chunk was stored at the directive's adjusted lines 2-4
// while its text came from physical lines 4-6, so the directive itself fell
// into no chunk and the ranges named the wrong text. Each non-blank line must
// be the text at its place in the chunk whose range holds it, and the call in
// F must still be recorded against F.
func TestGoChunker_LineDirectiveKeepsPhysicalLines(t *testing.T) {
	src := "package p\n//line generated.go:1\n\nvar (\n\tX = 1\n)\n\nfunc F() {\n\tG()\n}\n"
	c := NewGoChunker()
	chunks, err := c.Chunk("/x/p.go", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	for i, line := range strings.Split(src, "\n") {
		n := i + 1
		if strings.TrimSpace(line) == "" {
			continue
		}
		found := false
		for _, ch := range chunks {
			if ch.StartLine <= n && n <= ch.EndLine {
				lines := strings.Split(ch.Content, "\n")
				if k := n - ch.StartLine; k < len(lines) && lines[k] == line {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("line %d %q is not the text at that line of any chunk claiming it: %+v", n, line, chunks)
		}
	}

	refs, err := c.ExtractRefs("/x/p.go", []byte(src), chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	var called bool
	for _, r := range refs {
		for _, ch := range chunks {
			if ch.ID == r.ChunkID && ch.Name == "F" && r.RefType == RefCalls && r.RefName == "G" {
				called = true
			}
		}
	}
	if !called {
		t.Errorf("F's call to G not recorded: %+v", refs)
	}
}

// TestGoChunker_ZeroValueStillWindows defends Chunk's fallback for a GoChunker
// built without NewGoChunker: its generic chunker is nil, and without the
// fallback WindowUncovered dereferences it and the package clause is lost.
func TestGoChunker_ZeroValueStillWindows(t *testing.T) {
	chunks, err := (&GoChunker{}).Chunk("/x/demo.go", []byte("package demo\n\nfunc A() {}\n"))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	var window bool
	for _, c := range chunks {
		if c.Type == ChunkFile && strings.TrimSpace(c.Content) == "package demo" {
			window = true
		}
	}
	if !window || len(chunks) != 2 {
		t.Errorf("zero GoChunker gave %+v, want A and the package clause window", chunks)
	}
}
