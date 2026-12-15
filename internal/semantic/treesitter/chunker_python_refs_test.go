package treesitter

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// pythonRefsFixture covers each shape the task names: direct calls, self. and
// cls. method calls, imports, and a decorated function, plus a class whose
// methods make calls the class itself does not.
const pythonRefsFixture = `import os.path
from .helpers import load, save as store

def top():
    helper()
    load()

@app.route(register("/x"))
def decorated():
    helper()

class Repo:
    def get(self):
        self.fetch()
        return helper()

    @classmethod
    def make(cls):
        return cls.build()

def helper():
    helper()
`

// fakeEmbedder returns a fixed vector, so indexing needs no endpoint.
type fakeEmbedder struct{}

func (fakeEmbedder) Embed(context.Context, string) ([]float32, error) {
	return []float32{0.1, 0.2, 0.3, 0.4}, nil
}
func (fakeEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{0.1, 0.2, 0.3, 0.4}
	}
	return out, nil
}
func (fakeEmbedder) Dimensions() int { return 4 }
func (fakeEmbedder) Model() string   { return "fake" }

// newPythonIndex returns a real sqlite index fed by the factory the CLI
// builds, so the chunker under test is the Fallback-wrapped one the index
// actually sees rather than a bare PythonChunker.
func newPythonIndex(t *testing.T) (*semantic.SQLiteStorage, *semantic.IndexManager, string) {
	t.Helper()
	return newRefIndex(t, "py")
}

// newRefIndex is newPythonIndex for any extension: it fails unless the
// factory hands ext to the *Fallback wrapper the index really uses.
func newRefIndex(t *testing.T, ext string) (*semantic.SQLiteStorage, *semantic.IndexManager, string) {
	t.Helper()
	storage, err := semantic.NewSQLiteStorage(filepath.Join(t.TempDir(), "semantic.db"), 4)
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	t.Cleanup(func() {
		if err := storage.Close(); err != nil {
			t.Error(err)
		}
	})

	factory := semantic.NewChunkerFactory()
	RegisterAll(factory)
	if c, ok := factory.GetChunker(ext); !ok {
		t.Fatalf("no chunker registered for .%s", ext)
	} else if _, wrapped := c.(*Fallback); !wrapped {
		t.Fatalf("registered .%s chunker is %T, want the *Fallback the index uses", ext, c)
	}
	return storage, semantic.NewIndexManager(storage, fakeEmbedder{}, factory), t.TempDir()
}

func writePython(t *testing.T, dir, name, src string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// storedRefs returns each indexed chunk's stored edges as "type:name",
// sorted, keyed by chunk name.
func storedRefs(t *testing.T, storage *semantic.SQLiteStorage) map[string][]string {
	t.Helper()
	ctx := context.Background()
	chunks, err := storage.List(ctx, semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := make(map[string][]string, len(chunks))
	for _, c := range chunks {
		refs, err := storage.GetRefs(ctx, c.ID)
		if err != nil {
			t.Fatalf("GetRefs(%s): %v", c.Name, err)
		}
		edges := []string{}
		for _, r := range refs {
			edges = append(edges, string(r.RefType)+":"+r.RefName)
		}
		sort.Strings(edges)
		got[c.Name] = edges
	}
	return got
}

// Defends the epic 03 T1 success line: Python files indexed the way the CLI
// indexes them get call and import edges. Before T1 the Fallback wrapper hid
// any RefExtractor, so even a PythonChunker that extracted refs would have
// stored none. It also pins two ways copying GoChunker would go wrong for
// Python: an attribute access is not a type use, so no uses_type row; and a
// class chunk spans its methods, so attributing by line range alone would
// make Repo a caller of everything get and make call.
func TestPythonRefs_IndexedThroughTheRegisteredChunker(t *testing.T) {
	storage, mgr, dir := newPythonIndex(t)
	writePython(t, dir, "repo.py", pythonRefsFixture)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	got := storedRefs(t, storage)
	want := map[string][]string{
		// Top-level imports go to the file's first chunk, as GoChunker does.
		"top": {"calls:helper", "calls:load", "imports:load", "imports:path", "imports:save"},
		// app.route is a call through another object: a name match
		// (epic 28.2 T2), never a calls edge.
		"decorated": {"calls:helper", "calls:register", "calls_by_name:route"},
		"Repo":      {},
		"get":       {"calls:helper", "calls:self.fetch"},
		"make":      {"calls:cls.build"},
		// A call to itself is not an edge, as in GoChunker.
		"helper": {},
		// The clean-parse text window holding the file's top-level lines
		// (Epic 57 T2) is stored and owns no edge: its imports stay on the
		// first named chunk.
		"repo": {},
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
		for _, e := range edges {
			if strings.HasPrefix(e, string(semantic.RefUsesType)+":") {
				t.Errorf("%s has a uses_type edge %q; a Python attribute access is not a type use", name, e)
			}
		}
	}
}

// Defends against stale Python edges: an edit that removes a function's last
// call must leave it with none, through both the full index and the
// incremental update, and the edge must not survive under the chunk's
// unchanged ID.
func TestPythonRefs_EditDroppingLastCallClearsItsEdges(t *testing.T) {
	for name, reindex := range map[string]func(context.Context, *semantic.IndexManager, string) error{
		// A plain index of an edited file fails on a duplicate chunk ID
		// (filed as debt), so the full path is a --force re-index.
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
			storage, mgr, dir := newPythonIndex(t)
			ctx := context.Background()

			writePython(t, dir, "a.py", "def a():\n    b()\n\ndef b():\n    pass\n")
			if _, err := mgr.Index(ctx, dir, semantic.IndexOptions{}); err != nil {
				t.Fatalf("Index: %v", err)
			}
			if got := storedRefs(t, storage)["a"]; len(got) != 1 || got[0] != "calls:b" {
				t.Fatalf("precondition: a edges = %v, want [calls:b]", got)
			}

			writePython(t, dir, "a.py", "def a():\n    pass\n\ndef b():\n    pass\n")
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

// Defends "a wrong edge is worse than none" for code that does not parse:
// the fallback puts a text window over the lines around the error, and a call
// the grammar still found there (bad) must not become an edge from that
// window, while the clean function keeps its own.
func TestPythonRefs_NoEdgeFromAFallbackTextWindow(t *testing.T) {
	src := []byte("def ok():\n    good()\n\nbad(1)\nx = = 2\n")
	f := WithFallback(NewPythonChunker())
	chunks, err := f.Chunk("b.py", src)
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	refs, err := f.ExtractRefs("b.py", src, chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	byID := map[string]semantic.Chunk{}
	windows := 0
	for _, c := range chunks {
		byID[c.ID] = c
		if c.Type == semantic.ChunkFile {
			windows++
		}
	}
	if windows == 0 {
		t.Fatalf("precondition: no text window in %+v; the fixture no longer falls back", chunks)
	}
	if len(refs) != 1 || refs[0].RefName != "good" {
		t.Errorf("refs = %+v, want only ok's call to good", refs)
	}
	for _, r := range refs {
		c := byID[r.ChunkID]
		if c.Type == semantic.ChunkFile {
			t.Errorf("edge %s:%s attributed to a text window %+v", r.RefType, r.RefName, c)
		}
	}
}

// Defends where import edges land and what they name: an import inside a
// function belongs to that function, not to the file's first chunk, and a
// wildcard import names no symbol, so it records no edge.
func TestPythonRefs_LocalAndWildcardImports(t *testing.T) {
	src := []byte("from m import *\n\ndef first():\n    pass\n\ndef f():\n    import json\n")
	c := NewPythonChunker()
	chunks, err := c.Chunk("i.py", src)
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	refs, err := c.ExtractRefs("i.py", src, chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	names := map[string]string{}
	for _, ch := range chunks {
		names[ch.ID] = ch.Name
	}
	var got []string
	for _, r := range refs {
		got = append(got, names[r.ChunkID]+" "+string(r.RefType)+":"+r.RefName)
	}
	if strings.Join(got, ",") != "f imports:json" {
		t.Errorf("refs = %v, want [f imports:json]", got)
	}
}

// Defends "a wrong edge is worse than none": a call whose target the index
// cannot resolve writes no edge. obj.get() must not become calls:get, which
// would link it to the lone chunk named get; a dynamic call (call result,
// subscript, chained attribute) names nothing at all. Only the bare name and
// the self. receiver, which do resolve, are recorded.
func TestPythonRefs_UnresolvableCallsWriteNoEdge(t *testing.T) {
	storage, mgr, dir := newPythonIndex(t)
	writePython(t, dir, "m.py", `def get():
    pass

def user(obj, table, handlers):
    obj.get()
    obj.a.get()
    self.cache.get()
    table["get"]()
    handlers[0]()
    factory()()
    getattr(obj, "get")()
    (lambda: 1)()

class Box:
    def run(self):
        self.get()
`)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	got := storedRefs(t, storage)
	if _, ok := got["get"]; !ok {
		t.Fatal("precondition: the lone get chunk must be indexed")
	}
	// Only the calls that name a real target: the bare names factory and
	// getattr (a genuine call to the builtin), never get. obj.get(),
	// obj.a.get() and self.cache.get() are name matches (epic 28.2 T2),
	// which the resolver never links; the subscript calls are nothing.
	if want := "calls:factory,calls:getattr,calls_by_name:get,calls_by_name:get,calls_by_name:get"; strings.Join(got["user"], ",") != want {
		t.Errorf("user edges = %v, want %s", got["user"], want)
	}
	// self.get() is resolvable, so it is still recorded.
	if want := "calls:self.get"; strings.Join(got["run"], ",") != want {
		t.Errorf("run edges = %v, want %s", got["run"], want)
	}
}

// pythonRefStrings extracts refs and renders each as "chunk type:name".
func pythonRefStrings(t *testing.T, src string) []string {
	t.Helper()
	c := NewPythonChunker()
	chunks, err := c.Chunk("m.py", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	refs, err := c.ExtractRefs("m.py", []byte(src), chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	names := map[string]string{}
	for _, ch := range chunks {
		names[ch.ID] = ch.Name
	}
	var got []string
	for _, r := range refs {
		got = append(got, names[r.ChunkID]+" "+string(r.RefType)+":"+r.RefName)
	}
	return got
}

const pythonLocalShadowFixture = `def f():
    pass


def g():
    def f():
        pass

    f()


def class_g():
    class f:
        pass

    f()


def decorated_g():
    @staticmethod
    def f():
        pass

    f()


def global_outer():
    def f():
        pass

    def nested():
        global f
        f()


def kept():
    f()
`

// Defends Python's lexical scope: a nested def or class binds its name in the
// enclosing function, so a bare call to that name is not a call to the
// module-level chunk of the same name. A caller without that local binding, or
// a nested caller that explicitly declares the name global, keeps its genuine
// module-level edge.
func TestPythonRefs_LocalDefinitionShadowsModuleFunction(t *testing.T) {
	got := pythonRefStrings(t, pythonLocalShadowFixture)
	if strings.Join(got, ",") != "global_outer calls:f,kept calls:f" {
		t.Errorf("refs = %v, want only the global and unshadowed callers' edges to f", got)
	}
}

// Defends the boundary of a function's local scope: default arguments run in
// the enclosing scope, before the function body binds its nested definitions.
func TestPythonRefs_LocalDefinitionDoesNotShadowDefaultArgument(t *testing.T) {
	src := "def f():\n    pass\n\ndef g(arg=f()):\n    def f():\n        pass\n"
	got := pythonRefStrings(t, src)
	if strings.Join(got, ",") != "g calls:f" {
		t.Errorf("refs = %v, want the default argument's unshadowed edge to f", got)
	}
}

// pythonLocalBindingCases bind helper in run's scope one way each. Every run
// also calls other(), which nothing binds, so its edge proves the body was
// walked and a missing helper edge is the shadowing, not a skipped function.
// The nonlocal in class body case defends bindPythonBlock's nonlocals loop:
// without it the class scope claims helper and reads it from the module
// before its own assignment.
var pythonLocalBindingCases = []struct{ kind, body string }{
	{"parameter", "def run(helper):\n    helper()\n    other()\n"},
	{"typed parameter", "def run(helper: int):\n    helper()\n    other()\n"},
	{"default parameter", "def run(helper=1):\n    helper()\n    other()\n"},
	{"typed default parameter", "def run(helper: int = 1):\n    helper()\n    other()\n"},
	{"*args", "def run(*helper):\n    helper()\n    other()\n"},
	{"**kw", "def run(**helper):\n    helper()\n    other()\n"},
	{"keyword-only parameter", "def run(*, helper):\n    helper()\n    other()\n"},
	{"assignment", "def run():\n    helper = make()\n    helper()\n    other()\n"},
	{"chained assignment", "def run():\n    x = helper = make()\n    helper()\n    other()\n"},
	{"unpacking assignment", "def run():\n    a, (b, *helper) = make()\n    helper()\n    other()\n"},
	{"annotated assignment", "def run():\n    helper: int\n    helper()\n    other()\n"},
	{"augmented assignment", "def run():\n    helper += 1\n    helper()\n    other()\n"},
	{"for target", "def run():\n    for i, helper in make():\n        helper()\n    other()\n"},
	{"with target", "def run():\n    with make() as helper:\n        helper()\n    other()\n"},
	{"except target", "def run():\n    try:\n        pass\n    except E as helper:\n        helper()\n    other()\n"},
	{"walrus", "def run():\n    if (helper := make()):\n        helper()\n    other()\n"},
	{"walrus in comprehension", "def run():\n    [(helper := x) for x in make()]\n    helper()\n    other()\n"},
	{"lambda parameter", "def run():\n    return (lambda helper: helper())(other())\n"},
	{"match capture", "def run(x):\n    match x:\n        case helper:\n            pass\n    helper()\n    other()\n"},
	{"match as capture", "def run(x):\n    match x:\n        case [1, 2] as helper:\n            pass\n    helper()\n    other()\n"},
	{"match keyword capture", "def run(x):\n    match x:\n        case P(attr=helper):\n            pass\n    helper()\n    other()\n"},
	{"match splat capture", "def run(x):\n    match x:\n        case [1, *helper]:\n            pass\n    helper()\n    other()\n"},
	{"import", "def run():\n    import helper\n    helper()\n    other()\n"},
	{"import as", "def run():\n    import m as helper\n    helper()\n    other()\n"},
	{"from import", "def run():\n    from m import helper\n    helper()\n    other()\n"},
	{"from import as", "def run():\n    from m import x as helper\n    helper()\n    other()\n"},
	{"type alias", "def run():\n    type helper = int\n    helper()\n    other()\n"},
	{"nonlocal", "def run():\n    helper = make()\n    def inner():\n        nonlocal helper\n        helper()\n        other()\n"},
	{"nonlocal assigned", "def run():\n    helper = make()\n    def inner():\n        nonlocal helper\n        helper = 1\n        helper()\n        other()\n"},
	{"nonlocal in class body", "def run():\n    helper = make()\n    class C:\n        nonlocal helper\n        helper()\n        other()\n        helper = 1\n"},
}

// Defends Python's local scope beyond nested definitions: a name a function
// binds as a parameter, target, walrus, match capture or import is local for
// that function, so a bare call to it is not a call to the module-level
// helper and must write no edge that callers would resolve to helper.
func TestPythonRefs_LocalBindingShadowsModuleFunction(t *testing.T) {
	for _, tc := range pythonLocalBindingCases {
		t.Run(tc.kind, func(t *testing.T) {
			got := pythonRefStrings(t, "def helper():\n    pass\n\n\n"+tc.body)
			joined := "," + strings.Join(got, ",") + ","
			if strings.Contains(joined, " calls:helper,") {
				t.Errorf("refs = %v, want no edge to the locally bound helper", got)
			}
			if !strings.Contains(joined, " calls:other,") {
				t.Errorf("refs = %v, want the unbound other() edge kept", got)
			}
		})
	}
}

// Defends against over-shadowing: these names are not bound in the calling
// scope, so the call to helper is the module function and keeps its edge.
func TestPythonRefs_NonBindingKeepsModuleEdge(t *testing.T) {
	cases := []struct{ kind, body string }{
		{"unbound", "def run():\n    helper()\n"},
		{"name in a default value", "def run(x=helper):\n    helper()\n"},
		{"lambda parameter outside its body", "def run():\n    f = lambda helper: 0\n    helper()\n"},
		{"walrus in a lambda body", "def run():\n    f = lambda: (helper := 1)\n    helper()\n"},
		{"comprehension variable outside it", "def run():\n    [helper for helper in xs]\n    helper()\n"},
		{"attribute target", "def run(self):\n    self.helper = 1\n    helper()\n"},
		{"subscript target", "def run(d):\n    d[helper] = 1\n    helper()\n"},
		{"match class name", "def run(x):\n    match x:\n        case helper():\n            pass\n    helper()\n"},
		{"match value pattern", "def run(x):\n    match x:\n        case m.helper:\n            pass\n    helper()\n"},
		{"global over assignment", "def run():\n    global helper\n    helper = 1\n    helper()\n"},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			got := pythonRefStrings(t, "def helper():\n    pass\n\n\n"+tc.body)
			if !strings.Contains(","+strings.Join(got, ",")+",", ",run calls:helper,") {
				t.Errorf("refs = %v, want run's edge to module helper kept", got)
			}
		})
	}
}

// Defends the edges of a binding's scope, each case pinned by a call after
// the construct: a binding after the call still makes the whole body local;
// one in a nested function or a class body shadows neither the enclosing
// function's call nor a method's; a comprehension variable shadows only the
// calls inside its comprehension, and not its first iterable, which runs in
// the enclosing scope. want lists every helper edge, so a dropped edge and a
// kept false one both fail.
func TestPythonRefs_BindingScopeCornerCases(t *testing.T) {
	cases := []struct {
		kind, body string
		want       []string
	}{
		{"binding after the call",
			"def run():\n    helper()\n    helper = make()\n    helper()\n",
			nil},
		{"binding in a nested function",
			"def run():\n    def inner():\n        helper = 1\n        helper()\n    helper()\n",
			[]string{"run calls:helper"}},
		{"binding in a class body",
			"class C:\n    helper = 1\n\n    def m(self):\n        helper()\n\n\ndef run():\n    helper()\n",
			[]string{"m calls:helper", "run calls:helper"}},
		{"binding in a nested class body",
			"def run():\n    class C:\n        helper = 1\n\n        def m(self):\n            helper()\n    helper()\n",
			[]string{"run calls:helper", "run calls:helper"}},
		{"list comprehension variable",
			"def run():\n    [helper() for helper in xs]\n    helper()\n",
			[]string{"run calls:helper"}},
		{"set comprehension variable",
			"def run():\n    {helper() for helper in xs}\n    helper()\n",
			[]string{"run calls:helper"}},
		{"dict comprehension variable",
			"def run():\n    {k: helper() for k, helper in xs}\n    helper()\n",
			[]string{"run calls:helper"}},
		{"generator variable",
			"def run():\n    list(helper() for helper in xs)\n    helper()\n",
			[]string{"run calls:helper"}},
		{"comprehension variable in a later iterable",
			"def run():\n    [y for helper in xs for y in helper()]\n    helper()\n",
			[]string{"run calls:helper"}},
		{"comprehension variable in its condition",
			"def run():\n    [x for helper in xs if helper()]\n    helper()\n",
			[]string{"run calls:helper"}},
		{"first iterable runs outside",
			"def run():\n    [x for helper in helper()]\n    helper()\n",
			[]string{"run calls:helper", "run calls:helper"}},
		// A walrus in a lambda body binds in the lambda (EST-11774), as
		// does one in a comprehension inside it; one in a nested lambda
		// binds only there, and a lambda that only reads helper calls the
		// module function.
		{"walrus in a lambda",
			"def run():\n    f = lambda: ((helper := 1), helper())\n    helper()\n",
			[]string{"run calls:helper"}},
		{"walrus in a comprehension in a lambda",
			"def run():\n    f = lambda: ([(helper := x) for x in xs], helper())\n    helper()\n",
			[]string{"run calls:helper"}},
		{"walrus in a nested lambda",
			"def run():\n    f = lambda: (lambda: (helper := 1), helper())\n    helper()\n",
			[]string{"run calls:helper", "run calls:helper"}},
		{"lambda reading an outer name",
			"def run():\n    f = lambda: helper()\n    helper()\n",
			[]string{"run calls:helper", "run calls:helper"}},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			got := pythonRefStrings(t, "def helper():\n    pass\n\n\n"+tc.body)
			var helperEdges []string
			for _, r := range got {
				if strings.HasSuffix(r, " calls:helper") {
					helperEdges = append(helperEdges, r)
				}
			}
			sort.Strings(helperEdges)
			if strings.Join(helperEdges, ",") != strings.Join(tc.want, ",") {
				t.Errorf("helper edges = %v, want %v (all refs %v)", helperEdges, tc.want, got)
			}
		})
	}
}

// Defends a class body's own scope (EST-11775): a name the class body binds
// shadows a call made directly in the class body, so class C: helper = 1;
// x = helper() records no edge to the module helper. A class body runs in
// order and an unbound name falls through to the module, so only a binding
// that has already run shadows: a call before the binding, or in the value
// being assigned, keeps its edge, and a bare annotation binds nothing. A
// class nested in a function that binds the name later still reads the module,
// not the function. The class scope reaches
// no further than the class body's own statements and the parts of a nested
// def, lambda or comprehension that run there (a default, a first iterable):
// a method, a lambda body, a comprehension body and a nested class body do not
// see it, and the call after each class is a genuine module call that keeps its
// edge. want lists every helper edge, so a dropped edge and a kept false one
// both fail.
func TestPythonRefs_ClassBodyScope(t *testing.T) {
	after := "\n\ndef run():\n    helper()\n"
	cases := []struct {
		kind, body string
		want       []string
	}{
		{"assignment",
			"class C:\n    helper = 1\n    x = helper()\n" + after,
			[]string{"run calls:helper"}},
		{"binding after the call",
			"class C:\n    x = helper()\n    helper = 1\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"value of its own assignment",
			"class C:\n    helper = helper()\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"annotated assignment",
			"class C:\n    helper: int = 1\n    x = helper()\n" + after,
			[]string{"run calls:helper"}},
		{"bare annotation binds nothing",
			"class C:\n    helper: int\n    x = helper()\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"type alias",
			"class C:\n    type helper = int\n    x = helper()\n" + after,
			[]string{"run calls:helper"}},
		{"conditional binding before the call",
			"class C:\n    if flag:\n        helper = 1\n    x = helper()\n" + after,
			[]string{"run calls:helper"}},
		{"walrus earlier in the statement",
			"class C:\n    x = (helper := make()) and helper()\n" + after,
			[]string{"run calls:helper"}},
		{"for iterable runs before the target",
			"class C:\n    for helper in helper():\n        pass\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"def",
			"class C:\n    def helper(self):\n        pass\n    x = helper(None)\n" + after,
			[]string{"run calls:helper"}},
		{"nested class",
			"class C:\n    class helper:\n        pass\n    x = helper()\n" + after,
			[]string{"run calls:helper"}},
		{"import",
			"class C:\n    import helper\n    x = helper()\n" + after,
			[]string{"run calls:helper"}},
		{"from import as",
			"class C:\n    from m import x as helper\n    y = helper()\n" + after,
			[]string{"run calls:helper"}},
		{"for target",
			"class C:\n    for helper in xs:\n        helper()\n" + after,
			[]string{"run calls:helper"}},
		{"with target",
			"class C:\n    with make() as helper:\n        helper()\n" + after,
			[]string{"run calls:helper"}},
		{"walrus",
			"class C:\n    x = (helper := make())\n    y = helper()\n" + after,
			[]string{"run calls:helper"}},
		{"method default argument",
			"class C:\n    helper = 1\n\n    def m(self, x=helper()):\n        pass\n" + after,
			[]string{"run calls:helper"}},
		{"comprehension first iterable",
			"class C:\n    helper = 1\n    xs = [x for x in helper()]\n" + after,
			[]string{"run calls:helper"}},
		// A class body can unbind a name again: del, and the end of an
		// except ... as handler, which deletes its target. The module's
		// name is read after that (EST-11775 review).
		{"del unbinds",
			"class C:\n    helper = 1\n    del helper\n    x = helper()\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"del of several names unbinds each",
			"class C:\n    helper = 1\n    del other, helper\n    x = helper()\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"del in parentheses unbinds",
			"class C:\n    helper = 1\n    del (helper, other)\n    x = helper()\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"call before del is shadowed",
			"class C:\n    helper = 1\n    x = helper()\n    del helper\n" + after,
			[]string{"run calls:helper"}},
		{"rebinding after del shadows again",
			"class C:\n    helper = 1\n    del helper\n    helper = 2\n    x = helper()\n" + after,
			[]string{"run calls:helper"}},
		{"del of an attribute unbinds nothing",
			"class C:\n    helper = 1\n    del helper.x\n    x = helper()\n" + after,
			[]string{"run calls:helper"}},
		{"except target shadows in its handler",
			"class C:\n    try:\n        make()\n    except ValueError as helper:\n        helper()\n" + after,
			[]string{"run calls:helper"}},
		{"except target unbinds at the handler's end",
			"class C:\n    helper = 2\n    try:\n        make()\n    except ValueError as helper:\n        pass\n    y = helper()\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"except target is gone in finally",
			"class C:\n    helper = 2\n    try:\n        make()\n    except ValueError as helper:\n        pass\n    finally:\n        helper()\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"except star target unbinds",
			"class C:\n    helper = 2\n    try:\n        make()\n    except* ValueError as helper:\n        pass\n    y = helper()\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"global in the class body",
			"class C:\n    global helper\n    helper = 1\n    x = helper()\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"unbound in the class body",
			"class C:\n    x = helper()\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"base class runs outside",
			"class C(helper()):\n    helper = 1\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"method does not see it",
			"class C:\n    helper = 1\n\n    def m(self):\n        helper()\n" + after,
			[]string{"m calls:helper", "run calls:helper"}},
		{"lambda body does not see it",
			"class C:\n    helper = 1\n    f = lambda: helper()\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"comprehension body does not see it",
			"class C:\n    helper = 1\n    xs = [helper() for _ in ys]\n" + after,
			[]string{"C calls:helper", "run calls:helper"}},
		{"nested class body does not see it",
			"class C:\n    helper = 1\n\n    class D:\n        x = helper()\n" + after,
			[]string{"D calls:helper", "run calls:helper"}},
		{"module call after the class",
			"class C:\n    helper = 1\n\n\nhelper()\n",
			[]string{"helper calls:helper"}},
		{"class in a function sees the function",
			"def run():\n    helper = 1\n\n    class C:\n        x = helper()\n\n        def m(self):\n            helper()\n",
			nil},
		{"class binding later in a function reads the module",
			"def run():\n    helper = 1\n\n    class C:\n        x = helper()\n        helper = 2\n",
			[]string{"run calls:helper"}},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			got := pythonRefStrings(t, "def helper():\n    pass\n\n\n"+tc.body)
			var helperEdges []string
			for _, r := range got {
				if strings.HasSuffix(r, " calls:helper") {
					helperEdges = append(helperEdges, r)
				}
			}
			sort.Strings(helperEdges)
			if strings.Join(helperEdges, ",") != strings.Join(tc.want, ",") {
				t.Errorf("helper edges = %v, want %v (all refs %v)", helperEdges, tc.want, got)
			}
		})
	}
}

// Defends each scope push against slice aliasing (EST-11775 review): deep
// enough in nested functions the scope slice has spare capacity, and a lambda
// in a class's bases or keywords, a function's default or a comprehension's
// first iterable pushed its own scope into the same slot the class, function
// or comprehension scope sat in, before that scope's body was walked. The body
// then lost its own bindings and recorded a false edge.
func TestPythonRefs_ScopePushDoesNotAlias(t *testing.T) {
	nest := "def a():\n    def b():\n        def run():\n"
	cases := []struct{ kind, body string }{
		{"class with a lambda base",
			nest + "            class C((lambda: object)()):\n                helper = 1\n                x = helper()\n"},
		{"class with a lambda keyword",
			nest + "            class C(metaclass=(lambda: type)()):\n                helper = 1\n                x = helper()\n"},
		{"function with a lambda default",
			nest + "            def inner(x=lambda: 0):\n                helper = 1\n                helper()\n"},
		{"comprehension with a lambda first iterable",
			nest + "            [x for helper in (lambda: xs)() if helper()]\n"},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			got := pythonRefStrings(t, "def helper():\n    pass\n\n\n"+tc.body)
			for _, r := range got {
				if strings.HasSuffix(r, " calls:helper") {
					t.Errorf("refs = %v, want no edge to the locally bound helper", got)
				}
			}
		})
	}
}

// Defends module-level calls against the comprehension and lambda scopes they
// sit in (EST-11773): a module-level call belongs to the file's first chunk,
// here helper itself, but [helper() for helper in xs] and lambda helper:
// helper() call the comprehension variable or lambda parameter, not the module
// function. The plain helper() after each construct is a genuine module call
// and must keep its edge, as must a first iterable, which runs at module scope.
func TestPythonRefs_ModuleLevelComprehensionAndLambdaScopes(t *testing.T) {
	cases := []struct {
		kind, body string
		want       []string
	}{
		{"list comprehension variable",
			"[helper() for helper in xs]\nhelper()\n",
			[]string{"helper calls:helper"}},
		{"set comprehension variable",
			"{helper() for helper in xs}\nhelper()\n",
			[]string{"helper calls:helper"}},
		{"dict comprehension variable",
			"{k: helper() for k, helper in xs}\nhelper()\n",
			[]string{"helper calls:helper"}},
		{"generator variable",
			"list(helper() for helper in xs)\nhelper()\n",
			[]string{"helper calls:helper"}},
		{"first iterable runs at module scope",
			"[x for helper in helper()]\nhelper()\n",
			[]string{"helper calls:helper", "helper calls:helper"}},
		{"lambda parameter",
			"f = lambda helper: helper()\nhelper()\n",
			[]string{"helper calls:helper"}},
		{"walrus in a lambda",
			"f = lambda: ((helper := 1), helper())\nhelper()\n",
			[]string{"helper calls:helper"}},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			got := pythonRefStrings(t, "def helper():\n    pass\n\n\n"+tc.body)
			var helperEdges []string
			for _, r := range got {
				if strings.HasSuffix(r, " calls:helper") {
					helperEdges = append(helperEdges, r)
				}
			}
			if strings.Join(helperEdges, ",") != strings.Join(tc.want, ",") {
				t.Errorf("helper edges = %v, want %v (all refs %v)", helperEdges, tc.want, got)
			}
		})
	}
}

// Defends the stored refs rows and their resolution: neither locally shadowed
// call may become an edge to module-level f, while global and unshadowed
// callers still resolve to that chunk through a real sqlite index.
func TestPythonRefs_LocalDefinitionShadowsModuleFunctionInSQLite(t *testing.T) {
	storage, mgr, dir := newPythonIndex(t)
	writePython(t, dir, "shadow.py", pythonLocalShadowFixture)
	ctx := context.Background()
	if _, err := mgr.Index(ctx, dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	got := storedRefs(t, storage)
	for _, caller := range []string{"g", "class_g", "decorated_g"} {
		if len(got[caller]) != 0 {
			t.Errorf("%s stored refs = %v, want no edge to its local f", caller, got[caller])
		}
	}
	for _, caller := range []string{"global_outer", "kept"} {
		if edges := got[caller]; len(edges) != 1 || edges[0] != "calls:f" {
			t.Errorf("%s stored refs = %v, want [calls:f]", caller, edges)
		}
	}

	chunks, err := storage.List(ctx, semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var moduleF, globalOuterID, keptID string
	for _, ch := range chunks {
		switch ch.Name {
		case "f":
			moduleF = ch.ID
		case "global_outer":
			globalOuterID = ch.ID
		case "kept":
			keptID = ch.ID
		}
	}
	if moduleF == "" || globalOuterID == "" || keptID == "" {
		t.Fatalf("precondition: module f, global_outer and kept chunks must be indexed: %+v", chunks)
	}
	callers, err := storage.GetCallers(ctx, moduleF)
	if err != nil {
		t.Fatalf("GetCallers: %v", err)
	}
	gotCallers := make([]string, 0, len(callers))
	for _, caller := range callers {
		gotCallers = append(gotCallers, caller.ChunkID)
	}
	wantCallers := []string{globalOuterID, keptID}
	sort.Strings(gotCallers)
	sort.Strings(wantCallers)
	if strings.Join(gotCallers, ",") != strings.Join(wantCallers, ",") {
		t.Errorf("module f caller IDs = %v, want %v (global_outer and kept)", gotCallers, wantCallers)
	}
}

// Defends callers on a script entry point: main() under the __main__ guard lies
// in no chunk, and used to write no edge, so `callers main` answered empty for
// a function whose only caller is the script body. It belongs to the first
// chunk, as imports do.
func TestPythonRefs_ModuleLevelCallAttributedToFirstChunk(t *testing.T) {
	got := pythonRefStrings(t, "def main():\n    pass\n\nif __name__ == \"__main__\":\n    main()\n")
	if strings.Join(got, ",") != "main calls:main" {
		t.Errorf("refs = %v, want [main calls:main]", got)
	}
}

// Defends the recursion filter not eating module-level calls: a module-level
// call to the first chunk's own name is not recursion, so its edge is kept.
func TestPythonRefs_ModuleLevelCallToFirstChunkNameKeepsEdge(t *testing.T) {
	got := pythonRefStrings(t, "def run():\n    pass\n\nrun()\n")
	if strings.Join(got, ",") != "run calls:run" {
		t.Errorf("refs = %v, want [run calls:run]", got)
	}
}

// Defends "nothing to attribute to": a file with a call and no chunk yields no
// edge and no error rather than a panic or an edge with an empty chunk ID.
func TestPythonRefs_CallWithNoChunkYieldsNoEdge(t *testing.T) {
	c := NewPythonChunker()
	refs, err := c.ExtractRefs("s.py", []byte("print(1)\n"), nil)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	if len(refs) != 0 {
		t.Errorf("refs = %v, want none", refs)
	}
}

// Defends recursion being one rule: f() inside f and self.f() inside method f
// are the same act, so both write no self-edge. Before, the bare form was
// dropped and the self. form kept as calls:self.f, so `callers f` answered
// differently for two spellings of the same recursion. A call to a differently
// named method must still record its edge.
func TestPythonRefs_RecursionIsOneRuleForBareAndSelf(t *testing.T) {
	cases := map[string]string{
		"bare":      "def f():\n    f()\n",
		"self":      "class C:\n    def f(self):\n        self.f()\n",
		"cls":       "class C:\n    @classmethod\n    def f(cls):\n        cls.f()\n",
		"other":     "class C:\n    def f(self):\n        self.g()\n    def g(self):\n        pass\n",
		"bareOther": "def f():\n    g()\ndef g():\n    pass\n",
	}
	want := map[string]string{
		"bare": "", "self": "", "cls": "",
		"other": "f calls:self.g", "bareOther": "f calls:g",
	}
	for name, src := range cases {
		if got := strings.Join(pythonRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends the text-window exclusion in walkRefs: a call inside a region the
// grammar could not parse is code the extractor only sees as plain text, so an
// edge from it would name a target that was guessed. The other no-chunk test
// passes nil chunks and returns at the len(owners)==0 exit, so deleting the
// window guard broke no test until this one.
func TestPythonRefs_CallInsideAFallbackWindowYieldsNoEdge(t *testing.T) {
	// ok parses and helper() at module level parses; the unclosed call at the
	// end makes the rest of the file an error region, so the fallback windows
	// every line below `ok` — the line helper() sits on included.
	src := "def ok(x):\n    return x\n\nhelper()\n\nwhile True print(\n"
	fb := WithFallback(NewPythonChunker())
	chunks, reason, err := fb.ChunkWithFallback("m.py", []byte(src))
	if err != nil {
		t.Fatalf("ChunkWithFallback: %v", err)
	}
	if reason != semantic.FallbackParseFailed {
		t.Fatalf("reason = %q, want a parse failure: the fixture must exercise the fallback", reason)
	}
	var windowed bool
	for _, c := range chunks {
		if c.Type == semantic.ChunkFile && c.StartLine <= 4 && c.EndLine >= 4 {
			windowed = true
		}
	}
	if !windowed {
		t.Fatalf("no text window covers the helper() line: chunks = %+v", chunks)
	}

	refs, err := fb.ExtractRefs("m.py", []byte(src), chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	for _, r := range refs {
		if r.RefName == "helper" {
			t.Errorf("a call inside a text window recorded the edge %q, want none", r.RefName)
		}
	}
}

// Defends the seven requests.api wrapper edges lost with gotreesitter v0.58.0.
// These signatures and calls are the pinned psf/requests shapes. The raw calls
// survive, but Session.request makes their old global-name resolution ambiguous;
// the direct same-file function must win without selecting the method.
func TestPythonRefs_RequestsAPIWrappersResolveRequest(t *testing.T) {
	storage, mgr, dir := newPythonIndex(t)
	writePython(t, dir, "api.py", `def request(
    method: str, url: _t.UriType, **kwargs: Unpack[_t.RequestKwargs]
) -> Response:
    return session.request(method=method, url=url, **kwargs)


def get(
    url: _t.UriType, params: _t.ParamsType = None, **kwargs: Unpack[_t.GetKwargs]
) -> Response:
    return request("get", url, params=params, **kwargs)


def options(url: _t.UriType, **kwargs: Unpack[_t.RequestKwargs]) -> Response:
    return request("options", url, **kwargs)


def head(url: _t.UriType, **kwargs: Unpack[_t.RequestKwargs]) -> Response:
    kwargs.setdefault("allow_redirects", False)
    return request("head", url, **kwargs)


def post(
    url: _t.UriType,
    data: _t.DataType = None,
    json: _t.JsonType = None,
    **kwargs: Unpack[_t.PostKwargs],
) -> Response:
    return request("post", url, data=data, json=json, **kwargs)


def put(
    url: _t.UriType, data: _t.DataType = None, **kwargs: Unpack[_t.DataKwargs]
) -> Response:
    return request("put", url, data=data, **kwargs)


def patch(
    url: _t.UriType, data: _t.DataType = None, **kwargs: Unpack[_t.DataKwargs]
) -> Response:
    return request("patch", url, data=data, **kwargs)


def delete(url: _t.UriType, **kwargs: Unpack[_t.RequestKwargs]) -> Response:
    return request("delete", url, **kwargs)
`)
	writePython(t, dir, "sessions.py", `class Session:
    def request(self, method, url, **kwargs):
        pass
`)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	got := storedRefs(t, storage)
	for _, caller := range []string{"get", "options", "head", "post", "put", "patch", "delete"} {
		want := "calls:request"
		if caller == "head" {
			// kwargs.setdefault() is a name match (epic 28.2 T2), not a call edge.
			want += ",calls_by_name:setdefault"
		}
		if edges := strings.Join(got[caller], ","); edges != want {
			t.Errorf("%s edges = %v, want %s", caller, edges, want)
		}
	}
	chunks, err := storage.List(context.Background(), semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, ch := range chunks {
		if ch.Name != "request" || ch.Type != semantic.ChunkFunction || filepath.Base(ch.FilePath) != "api.py" {
			continue
		}
		callers, err := storage.GetCallers(context.Background(), ch.ID)
		if err != nil {
			t.Fatalf("GetCallers: %v", err)
		}
		if len(callers) != 7 {
			t.Errorf("request has %d resolved callers, want all seven wrappers: %+v", len(callers), callers)
		}
		return
	}
	t.Fatal("request chunk was not indexed")
}

// Defends the two decorated pytest fixture edges lost in requests' conftest.py.
// The calls remain attributed to the decorated definitions and must resolve to
// their same-file prepare_url, not a same-named helper in another module.
func TestPythonRefs_DecoratedRequestsFixturesResolvePrepareURL(t *testing.T) {
	storage, mgr, dir := newPythonIndex(t)
	writePython(t, dir, "conftest.py", `def prepare_url(value):
    httpbin_url = value.url.rstrip("/") + "/"

    def inner(*suffix):
        return urljoin(httpbin_url, "/".join(suffix))

    return inner


@pytest.fixture
def httpbin(httpbin):
    return prepare_url(httpbin)


@pytest.fixture
def httpbin_secure(httpbin_secure):
    return prepare_url(httpbin_secure)
`)
	writePython(t, dir, "other.py", "def prepare_url(value):\n    return value\n")
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	got := storedRefs(t, storage)
	for _, caller := range []string{"httpbin", "httpbin_secure"} {
		if edges := got[caller]; len(edges) != 1 || edges[0] != "calls:prepare_url" {
			t.Errorf("%s edges = %v, want its direct prepare_url call", caller, edges)
		}
	}
	chunks, err := storage.List(context.Background(), semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, ch := range chunks {
		if ch.Name != "prepare_url" || filepath.Base(ch.FilePath) != "conftest.py" {
			continue
		}
		callers, err := storage.GetCallers(context.Background(), ch.ID)
		if err != nil {
			t.Fatalf("GetCallers: %v", err)
		}
		if len(callers) != 2 {
			t.Errorf("prepare_url has %d resolved callers, want both fixtures: %+v", len(callers), callers)
		}
		return
	}
	t.Fatal("prepare_url chunk was not indexed")
}

// Defends Python's module-scope rule against nested classes: Outer.A is not
// visible as bare A in make, so an ambiguous call must not resolve to it merely
// because it is the only same-file chunk with that name.
func TestPythonRefs_NestedClassIsNotAModuleScopeTarget(t *testing.T) {
	storage, mgr, dir := newPythonIndex(t)
	writePython(t, dir, "a.py", `def make():
    return A()


class Outer:
    class A:
        pass
`)
	writePython(t, dir, "other.py", "class A:\n    pass\n")
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}
	if edges := storedRefs(t, storage)["make"]; len(edges) != 1 || edges[0] != "calls:A" {
		t.Fatalf("make edges = %v, want its raw A call", edges)
	}
	chunks, err := storage.List(context.Background(), semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	targets := 0
	for _, ch := range chunks {
		if ch.Name != "A" {
			continue
		}
		targets++
		callers, err := storage.GetCallers(context.Background(), ch.ID)
		if err != nil {
			t.Fatalf("GetCallers: %v", err)
		}
		if len(callers) != 0 {
			t.Errorf("A at %s:%d resolved callers %+v, want none because bare A is ambiguous and Outer.A is out of scope", ch.FilePath, ch.StartLine, callers)
		}
	}
	if targets != 2 {
		t.Fatalf("indexed %d A classes, want the nested and external declarations", targets)
	}
}
