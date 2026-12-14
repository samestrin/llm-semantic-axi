package treesitter

import (
	"context"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// cRefsFixture covers each shape epic 28.1 T1 names: a bare call, angled and
// quoted includes, and the calls that must write no edge: recursion, a call
// through a function-pointer parameter, through a local pointer and through
// a dereference, a same-file function-like macro, and a call in a file-scope
// initialiser; a field call is a calls_by_name name match (epic 28.2 T4).
const cRefsFixture = `#include <sys/stat.h>
#include "util/strbuf.h"

#define MAX(a, b) ((a) > (b) ? (a) : (b))

struct Point {
    int x;
};

int seed = compute();

int helper(int v) {
    return helper(v - 1);
}

static int run(int (*cb)(int), struct Point *p) {
    int (*fp)(int) = helper;
    helper(1);
    MAX(1, 2);
    cb(1);
    fp(2);
    (*cb)(3);
    p->ops.save();
    process(p);
    return 0;
}
`

// Defends the epic 28.1 T1 success line: a C file indexed the way the CLI
// indexes it (through the registered, Fallback-wrapped chunker) stores call
// and import edges. Before T1 CChunker had no ExtractRefs, so a C index held
// no edges and callers/refs answered "not indexed for edges". It also pins
// the no-edge cases: a struct holds no calls, and a call through a pointer or
// to a macro of this file names nothing the index can resolve.
func TestCRefs_IndexedThroughTheRegisteredChunker(t *testing.T) {
	storage, mgr, dir := newRefIndex(t, "c")
	writePython(t, dir, "run.c", cRefsFixture)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	got := storedRefs(t, storage)
	want := map[string][]string{
		// Includes go to the file's first chunk, named by the header's last
		// path segment without its extension.
		"Point": {"imports:stat", "imports:strbuf"},
		// helper(v - 1) inside helper is recursion.
		"helper": {},
		// p->ops.save() is a name match, never a calls edge.
		"run": {"calls:helper", "calls:process", "calls_by_name:save"},
	}
	for name, edges := range want {
		if strings.Join(got[name], ",") != strings.Join(edges, ",") {
			t.Errorf("%s edges = %v, want %v", name, got[name], edges)
		}
	}
	for name, edges := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected chunk %q with edges %v", name, edges)
		}
	}
}

// Defends against stale C edges: an edit that removes a function's last call
// must leave it with none, through both the full index and the incremental
// update.
func TestCRefs_EditDroppingLastCallClearsItsEdges(t *testing.T) {
	for name, reindex := range map[string]func(context.Context, *semantic.IndexManager, string) error{
		"index --force": func(ctx context.Context, mgr *semantic.IndexManager, dir string) error {
			_, err := mgr.Index(ctx, dir, semantic.IndexOptions{Force: true})
			return err
		},
		"update": func(ctx context.Context, mgr *semantic.IndexManager, dir string) error {
			_, err := mgr.Update(ctx, dir, semantic.UpdateOptions{})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			storage, mgr, dir := newRefIndex(t, "c")
			ctx := context.Background()

			writePython(t, dir, "a.c", "void a(void) {\n    b();\n}\n\nvoid b(void) {}\n")
			if _, err := mgr.Index(ctx, dir, semantic.IndexOptions{}); err != nil {
				t.Fatalf("Index: %v", err)
			}
			if got := storedRefs(t, storage)["a"]; len(got) != 1 || got[0] != "calls:b" {
				t.Fatalf("precondition: a edges = %v, want [calls:b]", got)
			}

			writePython(t, dir, "a.c", "void a(void) {\n}\n\nvoid b(void) {}\n")
			if err := reindex(ctx, mgr, dir); err != nil {
				t.Fatalf("re-index: %v", err)
			}
			for chunk, edges := range storedRefs(t, storage) {
				if len(edges) != 0 {
					t.Errorf("%s still has edges %v after the edit removed the file's last call", chunk, edges)
				}
			}
		})
	}
}

// Defends "a wrong edge is worse than none" for code that does not parse: a
// call or include the grammar still found inside a fallback text window must
// not become an edge, from the window or from any other chunk, while the
// clean function keeps its own.
func TestCRefs_NoEdgeFromAFallbackTextWindow(t *testing.T) {
	src := []byte("#include <a.h>\n\nint ok(void) {\n    good();\n    return 0;\n}\n\nint x = bad(1) +\n")
	f := WithFallback(NewCChunker())
	chunks, err := f.Chunk("b.c", src)
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	windows := 0
	for _, c := range chunks {
		if c.Type == semantic.ChunkFile {
			windows++
		}
	}
	if windows == 0 {
		t.Fatalf("precondition: no text window in %+v; the fixture no longer falls back", chunks)
	}
	refs, err := f.ExtractRefs("b.c", src, chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	if len(refs) != 1 || refs[0].RefName != "good" {
		t.Errorf("refs = %+v, want only ok's call to good", refs)
	}
}

// cRefStrings extracts refs with a bare CChunker and renders each as
// "chunk type:name", plus " on receiver" for a calls_by_name.
func cRefStrings(t *testing.T, src string) []string {
	t.Helper()
	c := NewCChunker()
	chunks, err := c.Chunk("m.c", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	refs, err := c.ExtractRefs("m.c", []byte(src), chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	names := map[string]string{}
	for _, ch := range chunks {
		names[ch.ID] = ch.Name
	}
	var got []string
	for _, r := range refs {
		got = append(got, refString(names[r.ChunkID], r))
	}
	return got
}

// Defends include names matching the other languages' imports: the header
// path's last segment without its extension, angled or quoted, one guarded
// by #ifdef included; all on the first chunk. A computed #include names no
// header and writes nothing.
func TestCRefs_IncludeNames(t *testing.T) {
	src := "#include <stdio.h>\n#include <sys/stat.h>\n#include \"a/b/util.h\"\n#include \"local.h\"\n#include <vector>\n#include CONFIG\n#ifdef X\n#include <x/y.h>\n#endif\n\nint first(void) { return 0; }\n\nint second(void) { return 0; }\n"
	want := "first imports:stdio,first imports:stat,first imports:util,first imports:local,first imports:vector,first imports:y"
	if got := strings.Join(cRefStrings(t, src), ","); got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
}

// Defends "nothing to attribute to": a file with an include and a call but no
// chunk yields no edge and no error rather than an edge with an empty chunk ID.
func TestCRefs_NoOwnerYieldsNoEdge(t *testing.T) {
	c := NewCChunker()
	refs, err := c.ExtractRefs("s.c", []byte("#include <a.h>\nint x = f();\n"), nil)
	if err != nil || len(refs) != 0 {
		t.Errorf("no chunks: refs = %v, err = %v; want none", refs, err)
	}
	if got := cRefStrings(t, "#include <a.h>\nint x = f();\n"); len(got) != 0 {
		t.Errorf("file with no definition: refs = %v, want none", got)
	}
}

// Defends the shadow rule epic 28.1 T1 takes from Python: a bare f() where f
// is bound locally in the caller (a parameter, a function-pointer parameter, a
// declaration in an enclosing block or a for init) calls that local, not the
// function f, so it writes no edge; the resolver would otherwise link it to
// any lone c chunk named f. C scopes are lexical blocks, so a local declared
// after the call, or in a block the call is outside of, does not shadow it,
// and a block-scope prototype declares the function itself. A dereference and
// a same-file function-like macro write nothing either, and a field call is
// only a calls_by_name name match (epic 28.2 T4), never a calls edge; a
// macro defined in another file cannot be told apart from a function and
// keeps its edge.
func TestCRefs_LocalBindingsAndMacrosRecordNoEdge(t *testing.T) {
	cases := map[string]string{
		"param":          "void f(int g) {\n    g();\n}\n",
		"fnPtrParam":     "void f(int (*cb)(int)) {\n    cb(1);\n}\n",
		"ptrReturnFn":    "int *f(void (*cb)(void)) {\n    cb();\n    return 0;\n}\n",
		"localPtr":       "void f(void) {\n    void (*h)(void) = 0;\n    h();\n}\n",
		"secondDecl":     "void f(void) {\n    int k, (*h)(void) = 0;\n    h();\n}\n",
		"outerBlock":     "void f(void) {\n    void (*h)(void) = 0;\n    if (1) {\n        h();\n    }\n}\n",
		"forInit":        "void f(void) {\n    for (void (*h)(void) = 0; ; ) {\n        h();\n    }\n}\n",
		"innerBlockOver": "void f(void) {\n    {\n        void (*h)(void) = 0;\n    }\n    h();\n}\n",
		"forInitOver":    "void f(void) {\n    for (int h = 0; h < 1; h++) {}\n    h();\n}\n",
		"declaredAfter":  "void f(void) {\n    h();\n    void (*h)(void) = 0;\n}\n",
		"localPrototype": "void f(void) {\n    void h(void);\n    h();\n}\n",
		"otherFunction":  "void a(int h) {}\n\nvoid b(void) {\n    h();\n}\n",
		"deref":          "void f(void (*cb)(void)) {\n    (*cb)();\n}\n",
		"field":          "void f(struct S *p, struct S s) {\n    p->g();\n    s.g();\n}\n",
		"sameFileMacro":  "#define M(x) (x)\n\nvoid f(void) {\n    M(1);\n}\n",
		"objectMacro":    "#define M g\n\nvoid f(void) {\n    M();\n}\n",
		"otherFileMacro": "void f(void) {\n    M(1);\n}\n",
	}
	want := map[string]string{
		"param": "", "fnPtrParam": "", "ptrReturnFn": "", "localPtr": "", "secondDecl": "",
		"outerBlock": "", "forInit": "",
		"innerBlockOver": "f calls:h", "forInitOver": "f calls:h", "declaredAfter": "f calls:h",
		"localPrototype": "f calls:h", "otherFunction": "b calls:h",
		"deref": "", "sameFileMacro": "",
		"field": "f calls_by_name:g on p,f calls_by_name:g on s",
		// Only a function-like macro is named by the rule; an object-like one
		// keeps its edge, as a call through it reads as a call to M.
		"objectMacro":    "f calls:M",
		"otherFileMacro": "f calls:M",
	}
	for name, src := range cases {
		if got := strings.Join(cRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends the recursion rule every edge language shares (epic 37 T1): f()
// inside function f writes no self-edge, while a call to another function
// from the same place keeps its own.
func TestCRefs_RecursionRecordsNoSelfEdge(t *testing.T) {
	src := "void f(void) {\n    f();\n    g();\n}\n\nvoid g(void) {}\n"
	if got, want := strings.Join(cRefStrings(t, src), ","), "f calls:g"; got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
}

// Defends attributing a call to the function_definition that encloses it, not
// to whichever chunk shares its line (EST-11866 review): in compact C two
// functions on one line each keep their own calls, and a call in a file-scope
// initialiser on a function's line belongs to no function and writes no edge.
func TestCRefs_CallBelongsToItsEnclosingFunctionNotItsLine(t *testing.T) {
	cases := map[string]string{
		"twoOnOneLine":   "void f(void){g();} void h(void){i();}\n",
		"fileScopeAfter": "void f(void){} int x=g();\n",
		"includeInFn":    "void f(void){} void h(void){\n#include \"part.h\"\n}\n",
	}
	want := map[string]string{
		"twoOnOneLine":   "f calls:g,h calls:i",
		"fileScopeAfter": "",
		"includeInFn":    "h imports:part",
	}
	for name, src := range cases {
		if got := strings.Join(cRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}
