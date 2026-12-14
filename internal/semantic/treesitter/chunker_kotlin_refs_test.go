package treesitter

import (
	"context"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// kotlinRefsFixture covers each shape epic 28 T3 names: a bare call, a bare
// Foo() (a constructor call, recorded like any bare call), a this. call to a
// method of the caller's own class, imports (a plain path, an alias, a
// wildcard), and the calls that must write no edge: one in an init block, one
// in a property initialiser and this.f() recursion. obj.f() is a
// calls_by_name name match, not a calls edge (epic 28.2).
const kotlinRefsFixture = `import a.b.Loader
import a.b.Saver as Store
import a.c.*

class Repo(val id: Int) {
    val size = compute()

    init {
        boot()
    }

    fun get(): Int {
        helper()
        Foo()
        this.fetch()
        obj.other()
        return 0
    }

    fun fetch() {
        this.fetch()
    }
}

fun helper() {
    helper()
}
`

// Defends the epic 28 T3 success line: a Kotlin file indexed the way the CLI
// indexes it (through the registered, Fallback-wrapped chunker) stores call
// and import edges. Before T3 KotlinChunker had no ExtractRefs, so a Kotlin
// index held no edges and callers/refs answered "not indexed for edges". It
// also pins the line-range traps: a class spans its methods, so Repo must not
// become a caller of everything get calls, and a call in an init block or a
// property initialiser has no function to belong to.
func TestKotlinRefs_IndexedThroughTheRegisteredChunker(t *testing.T) {
	storage, mgr, dir := newRefIndex(t, "kt")
	writePython(t, dir, "Repo.kt", kotlinRefsFixture)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	got := storedRefs(t, storage)
	want := map[string][]string{
		// Imports go to the file's first chunk, named by the last segment,
		// the alias ignored; the wildcard names nothing.
		"Repo": {"imports:Loader", "imports:Saver"},
		// obj.other() is a call through another object: a name match
		// (epic 28.2), never a calls edge.
		"get": {"calls:Foo", "calls:helper", "calls:this.fetch", "calls_by_name:other"},
		// this.fetch() inside fetch and helper() inside helper are recursion.
		"fetch":  {},
		"helper": {},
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

// Defends against stale Kotlin edges: an edit that removes a function's last
// call must leave it with none, through both the full index and the
// incremental update.
func TestKotlinRefs_EditDroppingLastCallClearsItsEdges(t *testing.T) {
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
			storage, mgr, dir := newRefIndex(t, "kt")
			ctx := context.Background()

			writePython(t, dir, "A.kt", "fun a() {\n    b()\n}\n\nfun b() {}\n")
			if _, err := mgr.Index(ctx, dir, semantic.IndexOptions{}); err != nil {
				t.Fatalf("Index: %v", err)
			}
			if got := storedRefs(t, storage)["a"]; len(got) != 1 || got[0] != "calls:b" {
				t.Fatalf("precondition: a edges = %v, want [calls:b]", got)
			}

			writePython(t, dir, "A.kt", "fun a() {\n}\n\nfun b() {}\n")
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
// call or import the grammar still found inside a fallback text window must
// not become an edge, from the window or from any other chunk, while the
// clean function keeps its own.
func TestKotlinRefs_NoEdgeFromAFallbackTextWindow(t *testing.T) {
	src := []byte("import a.b.C\n\nfun ok() {\n    good()\n}\n\nval x = bad(1) +\n")
	f := WithFallback(NewKotlinChunker())
	chunks, err := f.Chunk("B.kt", src)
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
	refs, err := f.ExtractRefs("B.kt", src, chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	if len(refs) != 1 || refs[0].RefName != "good" {
		t.Errorf("refs = %+v, want only ok's call to good", refs)
	}
}

// kotlinRefStrings extracts refs with a bare KotlinChunker and renders each as
// "chunk type:name".
func kotlinRefStrings(t *testing.T, src string) []string {
	t.Helper()
	c := NewKotlinChunker()
	chunks, err := c.Chunk("M.kt", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	refs, err := c.ExtractRefs("M.kt", []byte(src), chunks)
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

// Defends import names matching Python and Rust: the last segment of the
// path, the alias ignored, nothing for a wildcard; all on the first chunk.
func TestKotlinRefs_ImportNames(t *testing.T) {
	src := "package p\n\nimport a.b.C\nimport a.b.D as E\nimport a.b.*\nimport f\n\nfun first() {}\n\nfun second() {}\n"
	want := "first imports:C,first imports:D,first imports:f"
	if got := strings.Join(kotlinRefStrings(t, src), ","); got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
}

// Defends "nothing to attribute to": a file with an import and a call but no
// chunk yields no edge and no error rather than an edge with an empty chunk ID.
func TestKotlinRefs_NoOwnerYieldsNoEdge(t *testing.T) {
	c := NewKotlinChunker()
	refs, err := c.ExtractRefs("S.kts", []byte("import a.b\nval x = f()\n"), nil)
	if err != nil || len(refs) != 0 {
		t.Errorf("no chunks: refs = %v, err = %v; want none", refs, err)
	}
	if got := kotlinRefStrings(t, "import a.b\nprintln(f())\n"); len(got) != 0 {
		t.Errorf("script with no declaration: refs = %v, want none", got)
	}
}

// Defends the owner's recursion exception for Kotlin (EST-10504, 2026-12-03):
// a bare m() inside method m is the method calling itself, so, unlike Python
// and Rust, it records no self-edge; nor do f() inside function f and
// this.m() inside m. A call to a differently named function keeps its edge.
func TestKotlinRefs_RecursionRecordsNoSelfEdge(t *testing.T) {
	cases := map[string]string{
		"function":    "fun f() {\n    f()\n}\n",
		"bareMethod":  "fun m() {}\n\nclass C {\n    fun m() {\n        m()\n    }\n}\n",
		"thisMethod":  "class C {\n    fun m() {\n        this.m()\n    }\n}\n",
		"constructor": "class C {\n    constructor(x: Int) {\n        C()\n    }\n}\n",
		"other":       "class C {\n    fun m() {\n        n()\n    }\n}\n",
	}
	want := map[string]string{
		"function": "", "bareMethod": "", "thisMethod": "", "constructor": "",
		"other": "m calls:n",
	}
	for name, src := range cases {
		if got := strings.Join(kotlinRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends recording this.f only when the caller's own class holds a method
// f: the resolver links this.f to any lone kotlin chunk named f, a free
// function or another class's method. A secondary constructor is a caller of
// its own, and its constructor delegation this(...) is not a call. Every
// this.g() that writes no calls edge is a calls_by_name name match instead
// (epic 28.2), which the resolver never links.
func TestKotlinRefs_ThisCallNeedsAMethodInTheCallersClass(t *testing.T) {
	cases := map[string]string{
		"sameClass":   "class A {\n    fun f() {\n        this.g()\n    }\n\n    fun g() {}\n}\n",
		"otherClass":  "class A {\n    fun f() {\n        this.g()\n    }\n}\n\nclass B {\n    fun g() {}\n}\n",
		"freeFun":     "fun g() {}\n\nclass A {\n    fun f() {\n        this.g()\n    }\n}\n",
		"object":      "object O {\n    fun f() {\n        this.g()\n    }\n\n    fun g() {}\n}\n",
		"companion":   "class A {\n    companion object {\n        fun f() {\n            this.g()\n        }\n\n        fun g() {}\n    }\n}\n",
		"nested":      "class A {\n    fun g() {}\n\n    class B {\n        fun f() {\n            this.g()\n        }\n    }\n}\n",
		"constructor": "class A(val x: Int) {\n    constructor() : this(1) {\n        this.g()\n        setup()\n    }\n\n    fun g() {}\n}\n",
		"labelled":    "class A {\n    fun f() {\n        this@A.g()\n    }\n\n    fun g() {}\n}\n",
		"chained":     "class A {\n    fun f() {\n        this.x.g()\n        super.g()\n    }\n\n    fun g() {}\n}\n",
	}
	want := map[string]string{
		"sameClass": "f calls:this.g", "object": "f calls:this.g", "companion": "f calls:this.g",
		"otherClass": "f calls_by_name:g", "freeFun": "f calls_by_name:g",
		// this inside B is a B, which has no g.
		"nested":      "f calls_by_name:g",
		"constructor": "A calls:this.g,A calls:setup",
		// Only a plain this names the caller's own class.
		"labelled": "f calls_by_name:g", "chained": "f calls_by_name:g,f calls_by_name:g",
	}
	for name, src := range cases {
		if got := strings.Join(kotlinRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends the epic 28 T3 rule that this. names the caller's class only where
// Kotlin keeps it: an ordinary lambda keeps this, but inside an object
// expression, a receiver lambda, an extension function (member, top-level or
// local), an anonymous function or a local class, this is another object, so
// this.g() there must write no calls edge even though the caller's class has
// a g; it is a calls_by_name name match (epic 28.2), as is xs.forEach {}. A
// bare g() in the same places is still recorded, like any bare call.
func TestKotlinRefs_ThisIsTheCallersClassOnlyOutsideRebindingScopes(t *testing.T) {
	wrap := func(body string) string {
		return "class A {\n    fun f(xs: List<Int>, x: B) {\n" + body + "\n    }\n\n    fun g() {}\n}\n"
	}
	cases := map[string]string{
		"lambda":          wrap("        xs.forEach { this.g() }"),
		"lambdaArg":       wrap("        xs.map({ y -> this.g() })"),
		"letLambda":       wrap("        x.let { this.g() }"),
		"with":            wrap("        with(x) { this.g() }"),
		"apply":           wrap("        x.apply { this.g() }"),
		"run":             wrap("        x.run { this.g() }"),
		"dsl":             wrap("        html { body { this.g() } }"),
		"lambdaInWith":    wrap("        with(x) { xs.forEach { this.g() } }"),
		"objectExpr":      wrap("        val o = object : R {\n            override fun r() {\n                this.g()\n            }\n        }"),
		"localExt":        wrap("        fun Int.e() {\n            this.g()\n        }"),
		"localFun":        wrap("        fun e() {\n            this.g()\n        }"),
		"localClass":      wrap("        class L {\n            fun e() {\n                this.g()\n            }\n        }"),
		"anonymous":       wrap("        val h = fun(y: Int) { this.g() }"),
		"bareInReceiver":  wrap("        with(x) { g() }"),
		"memberExtension": "class A {\n    fun Int.f() {\n        this.g()\n    }\n\n    fun g() {}\n}\n",
		"topExtension":    "class A {\n    fun g() {}\n}\n\nfun A.f() {\n    this.g()\n}\n",
		"initBlock":       "class A {\n    init {\n        g()\n        this.g()\n    }\n\n    fun g() {}\n}\n",
	}
	want := map[string]string{
		"lambda": "f calls_by_name:forEach,f calls:this.g", "lambdaArg": "f calls_by_name:map,f calls:this.g",
		"letLambda": "f calls_by_name:let,f calls:this.g",
		// A local non-extension function keeps the enclosing this.
		"localFun": "f calls:this.g",
		// with(x) and html {} are bare calls themselves.
		"with": "f calls:with,f calls_by_name:g", "dsl": "f calls:html,f calls:body,f calls_by_name:g",
		"lambdaInWith": "f calls:with,f calls_by_name:forEach,f calls_by_name:g",
		"apply":        "f calls_by_name:apply,f calls_by_name:g", "run": "f calls_by_name:run,f calls_by_name:g",
		"objectExpr": "f calls_by_name:g", "localExt": "f calls_by_name:g",
		"localClass": "f calls_by_name:g", "anonymous": "f calls_by_name:g",
		"memberExtension": "f calls_by_name:g", "topExtension": "f calls_by_name:g",
		"bareInReceiver": "f calls:with,f calls:g",
		// An init block is no function: neither call has a caller.
		"initBlock": "",
	}
	for name, src := range cases {
		if got := strings.Join(kotlinRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}
