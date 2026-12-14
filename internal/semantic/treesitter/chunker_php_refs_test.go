package treesitter

import (
	"context"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// phpRefsFixture covers each shape epic 28.1 T3 names: a bare call, $this->,
// self:: and static:: calls to a method of the caller's own class, plain,
// aliased and grouped use statements, and the calls that must write no edge:
// recursion, $f(), new X() and a top-level script call. $obj->f(),
// parent::f(), Foo::f(), $this-> to a method the class does not hold and
// $this-> inside a static method are calls_by_name name matches (epic 28.2
// T4), never calls edges.
const phpRefsFixture = `<?php
namespace App\Service;

use App\Models\User;
use App\Util\{Strings, Arrays as Arr};
use function App\Helpers\format_name;

function helper($v) {
    return helper($v - 1);
}

function run($items) {
    helper(1);
    process($items);
    $f = 'helper';
    $f();
    $obj = new Thing();
    $obj->save();
    Thing::boot();
}

class Thing extends Base {
    public function save() {
        $this->validate();
        self::log();
        static::boot();
        $this->missing();
        parent::save();
        helper(2);
    }

    private function validate() {}

    public static function log() {
        $this->validate();
        self::boot();
    }

    public static function boot() {}
}

run([]);
`

// Defends the epic 28.1 T3 success line: a PHP file indexed the way the CLI
// indexes it (through the registered, Fallback-wrapped chunker) stores call
// and import edges. Before T3 PHPChunker had no ExtractRefs, so a PHP index
// held no edges and callers/refs answered "not indexed for edges". It also
// pins the no-edge cases: $f() and new X() name nothing the index can
// resolve, $obj->f(), parent::f() and Foo::f() are only name matches, and
// run([]) at the top of the script has no function to belong to.
func TestPHPRefs_IndexedThroughTheRegisteredChunker(t *testing.T) {
	storage, mgr, dir := newRefIndex(t, "php")
	writePython(t, dir, "thing.php", phpRefsFixture)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	got := storedRefs(t, storage)
	want := map[string][]string{
		// use statements go to the file's first chunk, named by the last
		// segment, the alias ignored; helper(v - 1) inside helper is
		// recursion.
		"helper": {"imports:Arrays", "imports:Strings", "imports:User", "imports:format_name"},
		"run":    {"calls:helper", "calls:process", "calls_by_name:boot", "calls_by_name:save"},
		"Thing":  {},
		"save": {"calls:helper", "calls:self.log", "calls:static.boot", "calls:this.validate",
			"calls_by_name:missing", "calls_by_name:save"},
		"validate": {},
		// A static method has no $this, so $this->validate() is only a
		// name match; self:: still names its class.
		"log":  {"calls:self.boot", "calls_by_name:validate"},
		"boot": {},
	}
	for name, edges := range want {
		if strings.Join(got[name], ",") != strings.Join(edges, ",") {
			t.Errorf("%s edges = %v, want %v", name, got[name], edges)
		}
	}
	for name, edges := range got {
		if _, ok := want[name]; !ok && len(edges) != 0 {
			t.Errorf("unexpected chunk %q with edges %v", name, edges)
		}
	}
}

// Defends against stale PHP edges: an edit that removes a function's last
// call must leave it with none, through both the full index and the
// incremental update.
func TestPHPRefs_EditDroppingLastCallClearsItsEdges(t *testing.T) {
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
			storage, mgr, dir := newRefIndex(t, "php")
			ctx := context.Background()

			writePython(t, dir, "a.php", "<?php\nfunction a() {\n    b();\n}\n\nfunction b() {}\n")
			if _, err := mgr.Index(ctx, dir, semantic.IndexOptions{}); err != nil {
				t.Fatalf("Index: %v", err)
			}
			if got := storedRefs(t, storage)["a"]; len(got) != 1 || got[0] != "calls:b" {
				t.Fatalf("precondition: a edges = %v, want [calls:b]", got)
			}

			writePython(t, dir, "a.php", "<?php\nfunction a() {\n}\n\nfunction b() {}\n")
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
// call or use statement the grammar still found inside a fallback text window
// must not become an edge, from the window or from any other chunk, while the
// clean function keeps its own.
func TestPHPRefs_NoEdgeFromAFallbackTextWindow(t *testing.T) {
	src := []byte("<?php\nfunction ok() {\n    good();\n}\n\nuse A\\B;\n$x = bad(1) +\n")
	f := WithFallback(NewPHPChunker())
	chunks, err := f.Chunk("b.php", src)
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
	refs, err := f.ExtractRefs("b.php", src, chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	if len(refs) != 1 || refs[0].RefName != "good" {
		t.Errorf("refs = %+v, want only ok's call to good", refs)
	}
}

// phpRefStrings extracts refs with a bare PHPChunker and renders each as
// "chunk type:name", plus " on receiver" for a calls_by_name.
func phpRefStrings(t *testing.T, src string) []string {
	t.Helper()
	c := NewPHPChunker()
	chunks, err := c.Chunk("m.php", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	refs, err := c.ExtractRefs("m.php", []byte(src), chunks)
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

// Defends use names matching the other languages' imports: the last segment
// of each name, the alias ignored, each name of a group (use A\{B, C}) on its
// own, use function and use const alike; all on the first chunk. A trait use
// inside a class body is not an import and writes nothing.
func TestPHPRefs_UseNames(t *testing.T) {
	src := "<?php\nuse Foo;\nuse A\\B\\C as D, E\\F;\nuse A\\{B, C\\X as Y};\nuse function A\\b;\nuse const A\\K;\n\nfunction first() {}\n\nclass Second {\n    use Tr;\n}\n"
	want := "first imports:Foo,first imports:C,first imports:F,first imports:B,first imports:X,first imports:b,first imports:K"
	if got := strings.Join(phpRefStrings(t, src), ","); got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
}

// Defends "nothing to attribute to": a file with a use statement and a call
// but no chunk yields no edge and no error rather than an edge with an empty
// chunk ID, and a top-level script call beside a function belongs to no
// function and writes no edge.
func TestPHPRefs_NoOwnerYieldsNoEdge(t *testing.T) {
	c := NewPHPChunker()
	refs, err := c.ExtractRefs("s.php", []byte("<?php\nuse A\\B;\nf();\n"), nil)
	if err != nil || len(refs) != 0 {
		t.Errorf("no chunks: refs = %v, err = %v; want none", refs, err)
	}
	if got := phpRefStrings(t, "<?php\nuse A\\B;\nf();\n"); len(got) != 0 {
		t.Errorf("file with no definition: refs = %v, want none", got)
	}
	if got := strings.Join(phpRefStrings(t, "<?php\nfunction g() {}\ng(); h();\n"), ","); got != "" {
		t.Errorf("top-level script call: refs = %q, want none", got)
	}
}

// Defends the receiver rules epic 28.1 T3 names. $this->f(), self::f() and
// static::f() are recorded only when the caller's own class or trait in the
// same file holds method f, since the resolver links on f alone and would
// otherwise reach any lone php chunk named f. $this is not bound in a static
// method, a static closure or a static arrow function, nor does it name the
// caller's class inside an anonymous class; a plain closure or arrow function
// keeps it. $f(), new X() and a namespaced \f() or N\f() name nothing the
// index can resolve, nor does a dynamic method name ($o->$m(), K::$m()).
// $obj->f(), $obj?->f(), parent::f(), Foo::f() and an
// unresolved $this->, self:: or static:: call write no calls edge, only a
// calls_by_name name match with the receiver as written (epic 28.2 T4).
func TestPHPRefs_ReceiverRules(t *testing.T) {
	cls := func(body string) string {
		return "<?php\nclass K {\n    public function m($o) {\n" + body + "\n    }\n\n    public function n() {}\n}\n"
	}
	cases := map[string]string{
		"thisOwn":        cls("$this->n();"),
		"thisNullsafe":   cls("$this?->n();"),
		"selfOwn":        cls("self::n();"),
		"staticOwn":      cls("static::n();"),
		"thisMissing":    cls("$this->x(); self::x(); static::x();"),
		"varCall":        cls("$f = 'n'; $f();"),
		"objCall":        cls("$o->n(); $o?->n();"),
		"dynamicMethod":  cls("$m = 'n'; $o->$m(); $o?->$m(); K::$m();"),
		"newCall":        cls("new K();"),
		"parentCall":     cls("parent::n();"),
		"namedScope":     cls("K::n(); Other::n();"),
		"qualified":      cls("\\n(); N\\n();"),
		"closure":        cls("$c = function () { $this->n(); };"),
		"arrow":          cls("$c = fn() => $this->n();"),
		"staticClosure":  cls("$c = static function () { $this->n(); self::n(); };"),
		"staticArrow":    cls("$c = static fn() => $this->n();"),
		"anonymousClass": cls("$a = new class { function n() {} function p() { $this->n(); } };"),
		"anonymousArgs":  cls("$a = new class($this->n(), q()) { function p() {} };"),
		"staticMethod":   "<?php\nclass K {\n    public static function m() {\n        $this->n();\n        static::n();\n    }\n\n    public function n() {}\n}\n",
		"trait":          "<?php\ntrait T {\n    public function m() {\n        $this->n();\n    }\n\n    public function n() {}\n}\n",
		"otherClass":     "<?php\nclass A {\n    public function n() {}\n}\n\nclass B {\n    public function m() {\n        $this->n();\n    }\n}\n",
		"freeFunction":   "<?php\nfunction n() {}\n\nfunction m() {\n    $this->n();\n    self::n();\n}\n",
		"recursion":      "<?php\nclass K {\n    public function m() {\n        $this->m();\n        self::m();\n        static::m();\n        m();\n    }\n}\n",
	}
	want := map[string]string{
		"thisOwn": "m calls:this.n", "thisNullsafe": "m calls:this.n",
		"selfOwn": "m calls:self.n", "staticOwn": "m calls:static.n",
		"thisMissing": "m calls_by_name:x on $this,m calls_by_name:x on self,m calls_by_name:x on static",
		"varCall":     "", "newCall": "", "qualified": "",
		// A dynamic method name names no method, not even a name match.
		"dynamicMethod": "",
		"objCall":       "m calls_by_name:n on $o,m calls_by_name:n on $o",
		"parentCall":    "m calls_by_name:n on parent",
		"namedScope":    "m calls_by_name:n on K,m calls_by_name:n on Other",
		"closure":       "m calls:this.n", "arrow": "m calls:this.n",
		"staticClosure":  "m calls_by_name:n on $this,m calls:self.n",
		"staticArrow":    "m calls_by_name:n on $this",
		"anonymousClass": "",
		// Its constructor arguments are evaluated in m, where $this is K.
		"anonymousArgs": "m calls:this.n,m calls:q",
		"staticMethod":  "m calls_by_name:n on $this,m calls:static.n",
		"trait":         "m calls:this.n",
		"otherClass":    "m calls_by_name:n on $this",
		"freeFunction":  "m calls_by_name:n on $this,m calls_by_name:n on self",
		// A receiver call to m inside m is recursion; a bare m() is the
		// free function m, not the method, and keeps its edge.
		"recursion": "m calls:m",
	}
	for name, src := range cases {
		if got := strings.Join(phpRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends attributing a call to the function or method that encloses it, not
// to whichever chunk shares its line: two functions on one line each keep
// their own calls, and a script call on a function's line belongs to no
// function and writes no edge.
func TestPHPRefs_CallBelongsToItsEnclosingFunctionNotItsLine(t *testing.T) {
	cases := map[string]string{
		"twoOnOneLine":   "<?php function f(){g();} function h(){i();}\n",
		"scriptAfter":    "<?php function f(){} g();\n",
		"methodsOneLine": "<?php class K { function a(){$this->b();} function b(){c();} }\n",
	}
	want := map[string]string{
		"twoOnOneLine":   "f calls:g,h calls:i",
		"scriptAfter":    "",
		"methodsOneLine": "a calls:this.b,b calls:c",
	}
	for name, src := range cases {
		if got := strings.Join(phpRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}
