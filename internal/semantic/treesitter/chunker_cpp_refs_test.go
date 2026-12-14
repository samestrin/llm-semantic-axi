package treesitter

import (
	"context"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// cppRefExtensions are the extensions epic 28.1 T2's success line names: a
// source file and the header the C++ chunker owns.
var cppRefExtensions = []string{"cpp", "h"}

// cppRefsFixture covers each shape epic 28.1 T2 names: a bare call, angled and
// quoted includes, this->f() on the caller's own class (inline and out of
// line, a lambda keeping this), and the calls that must write no edge:
// recursion, a call through a function-pointer parameter and a local pointer,
// a same-file function-like macro, a template call, and calls in a field
// initialiser and at namespace scope. obj.f(), p->f(), Type::f(), ns::f() and
// this->f() for a method the class does not hold are calls_by_name name
// matches (epic 28.2 T4), never calls edges.
const cppRefsFixture = `#include <sys/stat.h>
#include "util/strbuf.h"

#define MAX(a, b) ((a) > (b) ? (a) : (b))

namespace app {

int seed = compute();

class Widget {
    int size = measure();

    void draw() {
        this->paint();
        this->inherited();
        auto l = [this]() { this->paint(); };
        helper(1);
    }

    void paint();
};

void Widget::paint() {
    this->draw();
    this->paint();
}

}

int helper(int v) {
    return helper(v - 1);
}

static int run(int (*cb)(int), Widget *p, Widget w) {
    int (*fp)(int) = helper;
    helper(1);
    MAX(1, 2);
    cb(1);
    fp(2);
    (*cb)(3);
    p->paint();
    w.paint();
    Widget::create();
    std::move(w);
    convert<int>(1);
    process(p);
    return 0;
}
`

// Defends the epic 28.1 T2 success line: a C++ source or header indexed the
// way the CLI indexes it (through the registered, Fallback-wrapped chunker)
// stores call and import edges. Before T2 CppChunker had no ExtractRefs, so a
// C++ index held no edges and callers/refs answered "not indexed for edges".
// It also pins the no-edge cases: a call through a pointer, a macro of this
// file, a template call, and a call outside every function name nothing the
// index can resolve, and a receiver other than this or a qualified call is
// only a name match.
func TestCppRefs_IndexedThroughTheRegisteredChunker(t *testing.T) {
	for _, ext := range cppRefExtensions {
		t.Run(ext, func(t *testing.T) {
			storage, mgr, dir := newRefIndex(t, ext)
			writePython(t, dir, "run."+ext, cppRefsFixture)
			if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
				t.Fatalf("Index: %v", err)
			}

			got := storedRefs(t, storage)
			want := map[string][]string{
				// The namespace chunk is a file chunk; includes go to the
				// file's first named chunk.
				"app":    {},
				"Widget": {"imports:stat", "imports:strbuf"},
				// this->paint() twice (the lambda keeps this) and the bare
				// helper(1); this->inherited() names no method of Widget, so
				// it is a name match.
				"draw": {"calls:helper", "calls:this.paint", "calls:this.paint", "calls_by_name:inherited"},
				// Out of line, Widget's body is in this file: this->draw()
				// counts and this->paint() inside paint is recursion.
				"paint":  {"calls:this.draw"},
				"helper": {},
				"run": {"calls:helper", "calls:process", "calls_by_name:create",
					"calls_by_name:move", "calls_by_name:paint", "calls_by_name:paint"},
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
		})
	}
}

// Defends against stale C++ edges: an edit that removes a function's last call
// must leave it with none, through both the full index and the incremental
// update.
func TestCppRefs_EditDroppingLastCallClearsItsEdges(t *testing.T) {
	for _, ext := range cppRefExtensions {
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
			t.Run(ext+"/"+name, func(t *testing.T) {
				storage, mgr, dir := newRefIndex(t, ext)
				ctx := context.Background()

				writePython(t, dir, "a."+ext, "class K {\n    void m() {\n        this->n();\n        b();\n    }\n    void n() {}\n};\n\nvoid b() {}\n")
				if _, err := mgr.Index(ctx, dir, semantic.IndexOptions{}); err != nil {
					t.Fatalf("Index: %v", err)
				}
				if got := strings.Join(storedRefs(t, storage)["m"], ","); got != "calls:b,calls:this.n" {
					t.Fatalf("precondition: m edges = %v, want [calls:b calls:this.n]", got)
				}

				writePython(t, dir, "a."+ext, "class K {\n    void m() {\n    }\n    void n() {}\n};\n\nvoid b() {}\n")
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
}

// Defends "a wrong edge is worse than none" for code that does not parse: a
// call or include the grammar still found inside a fallback text window must
// not become an edge, from the window or from any other chunk, while the
// clean function keeps its own.
func TestCppRefs_NoEdgeFromAFallbackTextWindow(t *testing.T) {
	src := []byte("#include <a.h>\n\nint ok() {\n    good();\n    return 0;\n}\n\nint x = bad(1) +\n")
	for _, ext := range cppRefExtensions {
		t.Run(ext, func(t *testing.T) {
			f := WithFallback(NewCppChunker())
			chunks, err := f.Chunk("b."+ext, src)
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
			refs, err := f.ExtractRefs("b."+ext, src, chunks)
			if err != nil {
				t.Fatalf("ExtractRefs: %v", err)
			}
			if len(refs) != 1 || refs[0].RefName != "good" {
				t.Errorf("refs = %+v, want only ok's call to good", refs)
			}
		})
	}
}

// cppRefStrings extracts refs with a bare CppChunker for each of .cpp and .h,
// fails the test if the two disagree, and renders each ref as
// "chunk type:name".
func cppRefStrings(t *testing.T, src string) []string {
	t.Helper()
	var first []string
	for i, ext := range cppRefExtensions {
		c := NewCppChunker()
		path := "m." + ext
		chunks, err := c.Chunk(path, []byte(src))
		if err != nil {
			t.Fatalf("Chunk(%s): %v", path, err)
		}
		refs, err := c.ExtractRefs(path, []byte(src), chunks)
		if err != nil {
			t.Fatalf("ExtractRefs(%s): %v", path, err)
		}
		names := map[string]string{}
		for _, ch := range chunks {
			names[ch.ID] = ch.Name
		}
		got := []string{}
		for _, r := range refs {
			got = append(got, refString(names[r.ChunkID], r))
		}
		if i == 0 {
			first = got
		} else if strings.Join(got, ",") != strings.Join(first, ",") {
			t.Fatalf("%s refs %v differ from .%s refs %v", path, got, cppRefExtensions[0], first)
		}
	}
	return first
}

// Defends include names matching the C chunker's: the header path's last
// segment without its extension, angled or quoted, one guarded by #ifdef
// included; all on the first named chunk, whatever namespace follows. A
// computed #include names no header and writes nothing.
func TestCppRefs_IncludeNames(t *testing.T) {
	src := "#include <iostream>\n#include <sys/stat.h>\n#include \"a/b/util.hpp\"\n#include CONFIG\n#ifdef X\n#include <x/y.h>\n#endif\n\nnamespace ns {\nint first() { return 0; }\n}\n\nint second() { return 0; }\n"
	want := "first imports:iostream,first imports:stat,first imports:util,first imports:y"
	if got := strings.Join(cppRefStrings(t, src), ","); got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
}

// Defends "nothing to attribute to": a file with an include and a call but no
// function yields no edge and no error rather than an edge with an empty chunk
// ID.
func TestCppRefs_NoOwnerYieldsNoEdge(t *testing.T) {
	c := NewCppChunker()
	refs, err := c.ExtractRefs("s.cpp", []byte("#include <a.h>\nint x = f();\n"), nil)
	if err != nil || len(refs) != 0 {
		t.Errorf("no chunks: refs = %v, err = %v; want none", refs, err)
	}
	if got := cppRefStrings(t, "#include <a.h>\nint x = f();\n"); len(got) != 0 {
		t.Errorf("file with no definition: refs = %v, want none", got)
	}
}

// Defends T1's shadow and macro rules carried to C++: a bare f() where f is
// bound locally in the caller (a parameter of any kind, a local, a for or
// range-for variable, an if condition, a lambda parameter or init capture, a
// catch parameter) calls that local, not the function f, so it writes no edge.
// A local declared after the call, or in a block the call is outside of, does
// not shadow it, and a block-scope prototype declares the function itself. A
// same-file function-like macro writes nothing; one defined elsewhere cannot
// be told apart and keeps its edge.
func TestCppRefs_LocalBindingsAndMacrosRecordNoEdge(t *testing.T) {
	cases := map[string]string{
		"param":          "void f(int g) {\n    g();\n}\n",
		"refParam":       "void f(Fn& g) {\n    g();\n}\n",
		"defaultParam":   "void f(Fn g = nullptr) {\n    g();\n}\n",
		"variadicParam":  "template <class... A> void f(A... g) {\n    g();\n}\n",
		"fnPtrParam":     "void f(int (*cb)(int)) {\n    cb(1);\n}\n",
		"localPtr":       "void f() {\n    int (*h)(int) = g;\n    h(1);\n}\n",
		"localLambda":    "void f() {\n    auto h = []() {};\n    h();\n}\n",
		"outerBlock":     "void f() {\n    auto h = g;\n    if (true) {\n        h();\n    }\n}\n",
		"forInit":        "void f() {\n    for (auto h = g; ; ) {\n        h();\n    }\n}\n",
		"rangeFor":       "void f() {\n    for (auto& h : hs) {\n        h();\n    }\n}\n",
		"ifCondition":    "void f() {\n    if (auto h = g) {\n        h();\n    }\n}\n",
		"lambdaParam":    "void f() {\n    auto l = [](Fn h) { h(); };\n}\n",
		"lambdaInit":     "void f() {\n    auto l = [h = g]() { h(); };\n}\n",
		"catchParam":     "void f() {\n    try {\n    } catch (Fn& h) {\n        h();\n    }\n}\n",
		"innerBlockOver": "void f() {\n    {\n        auto h = g;\n    }\n    h();\n}\n",
		"lambdaOver":     "void f() {\n    auto l = [](Fn h) {};\n    h();\n}\n",
		"declaredAfter":  "void f() {\n    h();\n    auto h = g;\n}\n",
		"localPrototype": "void f() {\n    void h();\n    h();\n}\n",
		"sameFileMacro":  "#define M(x) (x)\n\nvoid f() {\n    M(1);\n}\n",
		"otherFileMacro": "void f() {\n    M(1);\n}\n",
	}
	want := map[string]string{
		"param": "", "refParam": "", "defaultParam": "", "variadicParam": "", "fnPtrParam": "",
		"localPtr": "", "localLambda": "", "outerBlock": "", "forInit": "", "rangeFor": "",
		"ifCondition": "", "lambdaParam": "", "lambdaInit": "", "catchParam": "",
		"innerBlockOver": "f calls:h", "lambdaOver": "f calls:h", "declaredAfter": "f calls:h",
		"localPrototype": "f calls:h", "sameFileMacro": "", "otherFileMacro": "f calls:M",
	}
	for name, src := range cases {
		if got := strings.Join(cppRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends epic 28.1 T2's no-edge list: a template call, an explicit operator
// call, obj.f(), p->f(), Type::f() and ns::f() name nothing the resolver can
// link safely (it links on the last name alone), so each writes no calls
// edge, while a bare call beside them keeps its own. The receiver and
// qualified calls are calls_by_name name matches instead (epic 28.2 T4),
// with the receiver as written, every qualifier included.
func TestCppRefs_ReceiverQualifiedTemplateAndOperatorCallsRecordNoEdge(t *testing.T) {
	cases := map[string]string{
		"template":  "void f() {\n    convert<int>(1);\n}\n",
		"operator":  "void f(T a, T b) {\n    auto c = operator+(a, b);\n}\n",
		"memberOp":  "void f(T a) {\n    a.operator()(1);\n}\n",
		"dot":       "void f(T obj) {\n    obj.g();\n}\n",
		"arrow":     "void f(T *p) {\n    p->g();\n}\n",
		"typeCall":  "void f() {\n    Type::g();\n}\n",
		"nsCall":    "void f() {\n    std::sort(a, b);\n}\n",
		"derefThis": "struct S {\n    void f() {\n        (*this).g();\n    }\n    void g() {}\n};\n",
		"bareKept":  "void f(T obj) {\n    obj.g();\n    g();\n}\n",
		"nested":    "void f() {\n    a::B::g();\n}\n",
		"chain":     "void f(T a) {\n    a.b->g();\n}\n",
		"global":    "void f() {\n    ::g();\n}\n",
		"tmplType":  "void f() {\n    B<int>::g();\n}\n",
		"tmplName":  "void f() {\n    B::g<int>();\n}\n",
		"tmplField": "void f(T a) {\n    a.template g<int>();\n}\n",
	}
	want := map[string]string{
		"dot":       "f calls_by_name:g on obj",
		"arrow":     "f calls_by_name:g on p",
		"typeCall":  "f calls_by_name:g on Type",
		"nsCall":    "f calls_by_name:sort on std",
		"derefThis": "f calls_by_name:g on (*this)",
		"bareKept":  "f calls_by_name:g on obj,f calls:g",
		"nested":    "f calls_by_name:g on a::B",
		"chain":     "f calls_by_name:g on a.b",
		"tmplType":  "f calls_by_name:g on B<int>",
	}
	for name, src := range cases {
		if got := strings.Join(cppRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends the this->f() rule epic 28.1 T2 takes from Java, C# and Kotlin
// (epic 28 Q1): this->f() is recorded, as this.f, only when the caller's own
// class holds a method f in the same file, written or declared in its body.
// An out-of-line Foo::bar counts Foo as its own class only when Foo's body is
// in the same file (and is the only class of that name there). A base class's
// method, a data member, a nested class's method or a method of a class
// declared elsewhere is not one this->f() can be tied to, so it writes no
// calls edge, only a calls_by_name name match on this (epic 28.2 T4). A
// lambda keeps this.
func TestCppRefs_ThisCallRecordedOnlyForTheCallersOwnClass(t *testing.T) {
	cases := map[string]string{
		"inlineHeld":      "struct S {\n    void a() {\n        this->b();\n    }\n    void b() {}\n};\n",
		"declaredHeld":    "struct S {\n    void a() {\n        this->b();\n    }\n    void b();\n};\n",
		"templateMember":  "struct S {\n    void a() {\n        this->b(1);\n    }\n    template <class T> void b(T) {}\n};\n",
		"templateClass":   "template <class T> class S {\n    void a() {\n        this->b();\n    }\n    void b() {}\n};\n",
		"notHeld":         "struct S {\n    void a() {\n        this->b();\n    }\n};\n",
		"dataMember":      "struct S {\n    void a() {\n        this->b();\n    }\n    Fn b;\n};\n",
		"fnPtrMember":     "struct S {\n    void a() {\n        this->b();\n    }\n    void (*b)();\n};\n",
		"nestedMethod":    "struct S {\n    struct In {\n        void b() {}\n    };\n    void a() {\n        this->b();\n    }\n};\n",
		"outerMethod":     "struct S {\n    void b() {}\n    struct In {\n        void a() {\n            this->b();\n        }\n    };\n};\n",
		"lambda":          "struct S {\n    void a() {\n        auto l = [this]() { this->b(); };\n    }\n    void b() {}\n};\n",
		"outOfLine":       "struct S {\n    void a();\n    void b();\n};\n\nvoid S::a() {\n    this->b();\n}\n",
		"outOfLineNested": "namespace n {\nstruct S {\n    void a();\n    void b();\n};\n}\n\nvoid n::S::a() {\n    this->b();\n}\n",
		"outOfLineTmpl":   "template <class T> struct S {\n    void a();\n    void b();\n};\n\ntemplate <class T> void S<T>::a() {\n    this->b();\n}\n",
		"outOfLineOther":  "void S::a() {\n    this->b();\n}\n",
		"outOfLineTwo":    "namespace x {\nstruct S {\n    void b();\n};\n}\nnamespace y {\nstruct S {\n    void b();\n};\n}\n\nvoid x::S::a() {\n    this->b();\n}\n",
		"freeFunction":    "void a() {\n    this->b();\n}\n\nvoid b() {}\n",
		"refReturn":       "struct S {\n    void a() {\n        this->b();\n        this->c();\n    }\n    int& b();\n    S* c() { return this; }\n};\n",
	}
	want := map[string]string{
		"inlineHeld":      "a calls:this.b",
		"declaredHeld":    "a calls:this.b",
		"templateMember":  "a calls:this.b",
		"templateClass":   "a calls:this.b",
		"lambda":          "a calls:this.b",
		"outOfLine":       "a calls:this.b",
		"outOfLineNested": "a calls:this.b",
		"outOfLineTmpl":   "a calls:this.b",
		"refReturn":       "a calls:this.b,a calls:this.c",
		"notHeld":         "a calls_by_name:b on this",
		"dataMember":      "a calls_by_name:b on this",
		"fnPtrMember":     "a calls_by_name:b on this",
		"nestedMethod":    "a calls_by_name:b on this",
		"outOfLineOther":  "a calls_by_name:b on this",
		"outOfLineTwo":    "a calls_by_name:b on this",
		"freeFunction":    "a calls_by_name:b on this",
	}
	for name, src := range cases {
		if got := strings.Join(cppRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends epic 28.1 T2's ownerless calls: a call in a field initialiser, a
// static member initialiser or at namespace scope has no function to belong
// to and writes no edge, from the class or namespace chunk or any other, even
// in a class local to a function; a constructor's member initialiser list
// belongs to the constructor.
func TestCppRefs_FieldInitialiserAndNamespaceScopeCallsHaveNoOwner(t *testing.T) {
	cases := map[string]string{
		"field":          "struct S {\n    int x = g();\n    void a() {}\n};\n",
		"braceField":     "struct S {\n    int x{g()};\n    void a() {}\n};\n",
		"staticMember":   "struct S {\n    static inline int x = g();\n    void a() {}\n};\n",
		"namespaceScope": "namespace n {\nint x = g();\nvoid a() {}\n}\n",
		"ctorInit":       "struct S {\n    int x;\n    S() : x(g()) {}\n};\n",
		"localClass":     "void f() {\n    struct L {\n        int x = g();\n    };\n}\n",
	}
	want := map[string]string{
		"ctorInit": "S calls:g",
	}
	for name, src := range cases {
		if got := strings.Join(cppRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends the recursion rule every edge language shares (epic 37 T1), with
// the Java and C# reading for methods: f() inside function f, and m() or
// this->m() inside method m, write no self-edge, while a call to another
// function from the same place keeps its own.
func TestCppRefs_RecursionRecordsNoSelfEdge(t *testing.T) {
	cases := map[string]string{
		"function":   "void f() {\n    f();\n    g();\n}\n\nvoid g() {}\n",
		"methodBare": "struct S {\n    void m() {\n        m();\n        g();\n    }\n};\n",
		"methodThis": "struct S {\n    void m() {\n        this->m();\n        g();\n    }\n};\n",
	}
	want := map[string]string{
		"function":   "f calls:g",
		"methodBare": "m calls:g",
		"methodThis": "m calls:g",
	}
	for name, src := range cases {
		if got := strings.Join(cppRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends attributing a call to the function_definition that encloses it, not
// to whichever chunk shares its line: two functions on one line each keep
// their own calls, a call in a namespace-scope initialiser on a function's
// line writes nothing, and a template function owns the calls in its body.
func TestCppRefs_CallBelongsToItsEnclosingFunctionNotItsLine(t *testing.T) {
	cases := map[string]string{
		"twoOnOneLine":   "void f(){g();} void h(){i();}\n",
		"fileScopeAfter": "void f(){} int x=g();\n",
		"template":       "template <class T> void f(T t) {\n    g();\n}\n",
		"includeInFn":    "void f(){} void h(){\n#include \"part.h\"\n}\n",
		"includeInNs":    "namespace n {\n#include \"part.h\"\nvoid f() {}\n}\n",
	}
	want := map[string]string{
		"twoOnOneLine":   "f calls:g,h calls:i",
		"fileScopeAfter": "",
		"template":       "f calls:g",
		"includeInFn":    "h imports:part",
		// A namespace is a file chunk but not a text window: an include in
		// its body belongs to the first named chunk.
		"includeInNs": "f imports:part",
	}
	for name, src := range cases {
		if got := strings.Join(cppRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends against a false edge through a data member: inside a method, a bare
// cb() where cb is a data member of the caller's own class (a std::function
// or a function pointer) calls that member, not a function cb, so it writes no
// edge, as a local binding does; the resolver would otherwise link it to any
// lone C++ chunk named cb. A member of another class does not shadow it, a
// method of the class keeps its bare-call edge, and a member declared inside
// an #ifdef in the class body counts as the class's own.
func TestCppRefs_DataMemberCallRecordsNoEdge(t *testing.T) {
	cases := map[string]string{
		"inline":       "struct S {\n    Fn cb;\n    void a() {\n        cb();\n    }\n};\n",
		"fnPtr":        "struct S {\n    void (*cb)();\n    void a() {\n        cb();\n    }\n};\n",
		"outOfLine":    "struct S {\n    Fn cb;\n    void a();\n};\n\nvoid S::a() {\n    cb();\n}\n",
		"ifdefMember":  "struct S {\n#ifdef X\n    Fn cb;\n#endif\n    void a() {\n        cb();\n    }\n};\n",
		"otherClass":   "struct T {\n    Fn cb;\n};\n\nstruct S {\n    void a() {\n        cb();\n    }\n};\n",
		"method":       "struct S {\n    void cb();\n    void a() {\n        cb();\n    }\n};\n",
		"freeFunction": "Fn cb;\n\nvoid a() {\n    cb();\n}\n",
		"ifdefMethod":  "struct S {\n#ifdef X\n    void b();\n#endif\n    void a() {\n        this->b();\n    }\n};\n",
		// A destructor or operator declaration is a member function, not a
		// data member named S or operator.
		"destructor": "struct S {\n    ~S();\n    void a() {\n        S();\n    }\n};\n",
	}
	want := map[string]string{
		"otherClass":   "a calls:cb",
		"method":       "a calls:cb",
		"freeFunction": "a calls:cb",
		"ifdefMethod":  "a calls:this.b",
		"destructor":   "a calls:S",
	}
	for name, src := range cases {
		if got := strings.Join(cppRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}
