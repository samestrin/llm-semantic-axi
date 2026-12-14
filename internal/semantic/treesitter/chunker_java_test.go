package treesitter

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/odvcencio/gotreesitter"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// The line numbers asserted below are positions in this sample, so the sample
// is a literal here, with the expectations next to it.
const javaSample = `package com.example;

import java.util.List;

public interface Greeter {
    String greet(String name);
}

@Deprecated
public class UserService implements Greeter {
    private final List<String> names;

    public UserService(List<String> names) {
        this.names = names;
    }

    @Override
    public String greet(String name) {
        return "hi " + name;
    }

    static class Inner {
        void run() {}
    }
}

enum Color {
    RED, GREEN;

    String lower() {
        return name().toLowerCase();
    }
}

record Point(int x, int y) {
    Point {
        if (x < 0) throw new IllegalArgumentException();
    }

    int sum() {
        return x + y;
    }
}

@interface Marker {}
`

// Defends same-line overloads against sharing a chunk ID: both declarations
// must survive the real index write as separate sqlite rows.
func TestJavaIndex_SameLineOverloadsGetDistinctChunks(t *testing.T) {
	storage, mgr, dir := newRefIndex(t, "java")
	writePython(t, dir, "A.java", "class A { void f(int x) {} void f(String s) {} }\n")

	result, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if len(result.Errors) != 0 {
		t.Fatalf("Index reported errors: %v", result.Errors)
	}
	chunks, err := storage.List(context.Background(), semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := map[string]string{}
	for _, c := range chunks {
		if c.Type == semantic.ChunkMethod && c.Name == "f" {
			got[c.Content] = c.ID
		}
	}
	if len(got) != 2 || got["void f(int x) {}"] == "" || got["void f(String s) {}"] == "" {
		t.Fatalf("stored overload rows = %+v, want both method bodies; all rows: %+v", got, chunks)
	}
	if got["void f(int x) {}"] == got["void f(String s) {}"] {
		t.Errorf("same-line overloads share ID %q", got["void f(int x) {}"])
	}
}

// Defends NodeToChunk's column mapping with two declarations on one line:
// tree-sitter columns are zero-based and must survive into the chunks.
func TestJavaChunker_SameLineOverloadsRecordStartColumns(t *testing.T) {
	src := "class A { void f(int x) {} void f(String s) {} }\n"
	chunks, err := NewJavaChunker().Chunk("A.java", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	got := map[string]int{}
	for _, c := range chunks {
		if c.Type == semantic.ChunkMethod && c.Name == "f" {
			got[c.Content] = c.StartCol
		}
	}
	if len(got) != 2 || got["void f(int x) {}"] != 10 || got["void f(String s) {}"] != 27 {
		t.Errorf("overload start columns = %+v, want int at 10 and String at 27", got)
	}
}

func TestJavaChunker_Extensions(t *testing.T) {
	// The extension is the dispatcher's registry key; "java" only.
	got := NewJavaChunker().SupportedExtensions()
	if len(got) != 1 || got[0] != "java" {
		t.Errorf("SupportedExtensions() = %v, want [java]", got)
	}
}

func TestJavaChunker_NamesTypesAndLineRanges(t *testing.T) {
	// Defends the task's "done when": each class, interface, enum, record and
	// method comes back with the right name, type and 1-based line range.
	// An off-by-one here makes every search hit open the wrong lines.
	chunks, err := NewJavaChunker().Chunk("Sample.java", []byte(javaSample))
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	byKey := map[string]semantic.Chunk{}
	for _, c := range chunks {
		byKey[c.Name+"/"+c.Type.String()+"/"+strconv.Itoa(c.StartLine)] = c
	}

	// UserService starts at its @Deprecated annotation (line 9), which is part
	// of the declaration's modifiers; greet likewise starts at @Override.
	want := []struct {
		name       string
		typ        semantic.ChunkType
		start, end int
	}{
		{"Greeter", semantic.ChunkInterface, 5, 7},
		{"greet", semantic.ChunkMethod, 6, 6},
		{"UserService", semantic.ChunkStruct, 9, 25},
		{"UserService", semantic.ChunkMethod, 13, 15},
		{"greet", semantic.ChunkMethod, 17, 20},
		{"Inner", semantic.ChunkStruct, 22, 24},
		{"run", semantic.ChunkMethod, 23, 23},
		{"Color", semantic.ChunkStruct, 27, 33},
		{"lower", semantic.ChunkMethod, 30, 32},
		{"Point", semantic.ChunkStruct, 35, 43},
		{"Point", semantic.ChunkMethod, 36, 38},
		{"sum", semantic.ChunkMethod, 40, 42},
		{"Marker", semantic.ChunkInterface, 45, 45},
	}
	for _, w := range want {
		c, ok := byKey[w.name+"/"+w.typ.String()+"/"+strconv.Itoa(w.start)]
		if !ok {
			t.Errorf("missing %s chunk %q in %v", w.typ, w.name, chunks)
			continue
		}
		if c.StartLine != w.start || c.EndLine != w.end {
			t.Errorf("%q (%s) lines = %d-%d, want %d-%d", w.name, w.typ, c.StartLine, c.EndLine, w.start, w.end)
		}
	}
	if len(chunks) != len(want) {
		t.Errorf("got %d chunks, want %d: %v", len(chunks), len(want), chunks)
	}
}

func TestJavaChunker_ConstructorsAndInterfaceMethods(t *testing.T) {
	// A constructor shares its class's name; it must still be chunked (as a
	// method), or "how is UserService built" has no answer in the index. The
	// compact record constructor is the same case. (A bodyless interface method
	// is chunked too: its signature is what answers "what does Greeter require".)
	chunks, err := NewJavaChunker().Chunk("Sample.java", []byte(javaSample))
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	var ctors []semantic.Chunk
	for _, c := range chunks {
		if c.Name == "UserService" && c.Type == semantic.ChunkMethod {
			ctors = append(ctors, c)
		}
		if c.Name == "Point" && c.Type == semantic.ChunkMethod {
			ctors = append(ctors, c)
		}
	}
	if len(ctors) != 2 {
		t.Fatalf("got %d constructor chunks, want 2: %v", len(ctors), ctors)
	}
	if ctors[0].StartLine != 13 || ctors[0].EndLine != 15 {
		t.Errorf("constructor lines = %d-%d, want 13-15", ctors[0].StartLine, ctors[0].EndLine)
	}
}

func TestJavaChunker_MethodKeepsItsAnnotation(t *testing.T) {
	// @Override sits in the method's modifiers; dropping it would strip the
	// one-line statement of what the method is for from the stored content.
	chunks, err := NewJavaChunker().Chunk("Sample.java", []byte(javaSample))
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	var greet semantic.Chunk
	for _, c := range chunks {
		if c.Name == "greet" && c.StartLine == 17 {
			greet = c
		}
	}
	if !strings.HasPrefix(greet.Content, "@Override") {
		t.Errorf("greet content lost its annotation: %q", greet.Content)
	}
	// The signature is what results display; "@Override" alone would hide the method.
	if greet.Signature != "public String greet(String name)" {
		t.Errorf("greet signature = %q", greet.Signature)
	}
	var got string
	for _, c := range chunks {
		if c.Name == "UserService" && c.Type == semantic.ChunkStruct {
			got = c.Signature
		}
	}
	if got != "public class UserService implements Greeter" {
		t.Errorf("annotated class signature = %q", got)
	}
}

func TestJavaChunker_ChunkFields(t *testing.T) {
	// Every chunk must be storable: ID, language tag, path, valid line range.
	chunks, err := NewJavaChunker().Chunk("Sample.java", []byte(javaSample))
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	for _, c := range chunks {
		if c.ID == "" || c.Language != "java" || c.FilePath != "Sample.java" ||
			c.StartLine <= 0 || c.EndLine < c.StartLine || c.Content == "" || c.Signature == "" {
			t.Errorf("bad chunk: %+v", c)
		}
	}
}

func TestJavaChunker_EmptySourceYieldsNoChunks(t *testing.T) {
	// Empty or declaration-free files are normal input: no error, no chunks.
	for _, src := range []string{"", "package a;\n"} {
		chunks, err := NewJavaChunker().Chunk("E.java", []byte(src))
		if err != nil || len(chunks) != 0 {
			t.Errorf("Chunk(%q) = %d chunks, err %v; want 0, nil", src, len(chunks), err)
		}
	}
}

func TestJavaChunker_SyntaxErrorIsReported(t *testing.T) {
	// A broken file must return ErrParseTree so the fallback wrapper can window
	// it instead of the walk silently passing a partial file off as whole.
	_, err := NewJavaChunker().Chunk("B.java", []byte("class A { void f( { \n"))
	if err == nil {
		t.Error("expected ErrParseTree for broken source")
	}
}

func TestJavaChunker_AnnotationTypeElementsAreChunked(t *testing.T) {
	// An annotation's elements are its API: without a chunk for value(), a
	// search for "what does @A take" returns nothing for code that exists,
	// which reads as "none exist" rather than "not indexed".
	src := "@interface A { String value(); int n() default 1; }\n"
	chunks, err := NewJavaChunker().Chunk("A.java", []byte(src))
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	got := map[string]semantic.Chunk{}
	for _, c := range chunks {
		got[c.Name] = c
	}
	for _, name := range []string{"value", "n"} {
		c, ok := got[name]
		if !ok {
			t.Errorf("missing chunk for annotation element %q in %v", name, chunks)
			continue
		}
		if c.Type != semantic.ChunkMethod {
			t.Errorf("%q type = %s, want %s", name, c.Type, semantic.ChunkMethod)
		}
	}
	if c := got["value"]; c.Signature != "String value();" {
		t.Errorf("value signature = %q", c.Signature)
	}
	if len(chunks) != 3 {
		t.Errorf("got %d chunks, want 3 (A, value, n): %v", len(chunks), chunks)
	}
}

// namelessJava holds source the Java grammar parses to a declaration with no
// name. The two pinned parser versions disagree on which: v0.13.4 makes
// "class { }" a class_declaration with a missing name and turns a nameless
// method into ERROR nodes, while v0.58.0 turns the nameless class into ERROR
// nodes and makes "void () {}" a method_declaration with no name. Keeping
// both means the guards are reached on either version (Epic 49 ledger row 6).
var namelessJava = []string{
	"class { }\n",
	"class A { void () {} }\n",
}

// javaDeclarations is every node type the walk hands to extractType or
// extractMethod.
var javaDeclarations = map[string]bool{
	"class_declaration": true, "enum_declaration": true, "record_declaration": true,
	"interface_declaration": true, "annotation_type_declaration": true,
	"method_declaration": true, "constructor_declaration": true, "compact_constructor_declaration": true,
	"annotation_type_element_declaration": true,
}

// namelessDeclarations returns each declaration node below n whose name
// field is empty.
func namelessDeclarations(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) []*gotreesitter.Node {
	var out []*gotreesitter.Node
	for i := 0; i < n.NamedChildCount(); i++ {
		child := n.NamedChild(i)
		if javaDeclarations[child.Type(lang)] && GetNodeText(GetChildByFieldName(child, "name", lang), src) == "" {
			out = append(out, child)
		}
		out = append(out, namelessDeclarations(child, lang, src)...)
	}
	return out
}

func TestJavaChunker_NamelessDeclarationIsDropped(t *testing.T) {
	// The name guards in extractType and extractMethod: a declaration whose name
	// is missing must not become a chunk named "", which would be stored and
	// returned as a hit nobody can identify. Each fixture goes through the
	// whole walk, and every nameless declaration node the grammar produces is
	// also handed to both extract functions directly, since each reads the same
	// name field: v0.58.0 makes no nameless type declaration at all, so its
	// only route to extractType's guard is this direct call.
	c := NewJavaChunker()
	var nameless []*gotreesitter.Node
	for _, s := range namelessJava {
		src := []byte(s)
		chunks, _ := c.Chunk("a.java", src)
		for _, ch := range chunks {
			if ch.Name == "" {
				t.Errorf("Chunk(%q) emitted a nameless chunk: %+v", s, ch)
			}
		}

		tree, err := ParseSource(src, c.lang)
		if err != nil {
			t.Fatal(err)
		}
		defer tree.Release()
		for _, decl := range namelessDeclarations(tree.RootNode(), c.lang, src) {
			nameless = append(nameless, decl)
			var out []semantic.Chunk
			c.extractType(decl, src, "a.java", &out, semantic.ChunkStruct)
			c.extractMethod(decl, src, "a.java", &out)
			if len(out) != 0 {
				t.Errorf("%s in %q: extractType/extractMethod emitted chunks for a nameless declaration: %+v", decl.Type(c.lang), s, out)
			}
		}
	}
	if len(nameless) == 0 {
		t.Fatal("no fixture parses to a nameless declaration, so the name guards are untested: add source this grammar makes nameless")
	}
}

// javaRefsFixture covers each shape epic 28 T1 names: a bare call, a this.
// call to an own-class method, a bare call to the caller's own name, imports
// (a plain one, a static one, a wildcard), calls in a field initialiser and a
// static block, a constructor's calls with this(...), super(...) and new X(),
// this.f() with no own-class f, this.f() in an anonymous class and in a lambda.
const javaRefsFixture = `package com.example;

import java.util.List;
import static java.util.Collections.emptyList;
import java.io.*;

public class Repo extends Base {
    private int size = compute();

    static {
        boot();
    }

    public Repo() {
        this(0);
    }

    public Repo(int n) {
        super(n);
        Object o = new Helper();
        init();
    }

    public int get() {
        this.fetch();
        helper();
        get();
        this.missing();
        Runnable r = () -> this.fetch();
        Runnable a = new Runnable() {
            public void run() {
                this.fetch();
            }
        };
        return 0;
    }

    void fetch() {
        this.fetch();
    }
}
`

// Defends the epic 28 T1 success line: a Java file indexed the way the CLI
// indexes it (through the registered, Fallback-wrapped chunker) stores call
// and import edges. Before T1 JavaChunker had no ExtractRefs, so a Java index
// held no edges and callers/refs answered "not indexed for edges". It also
// pins every no-edge case the plan names: a field initialiser and a static
// block have no method to belong to; this(...), super(...) and new X() name a
// constructor, not a method; and get() inside get is the method itself
// (owner decision, 2026-12-03), while the lambda keeps this.fetch(). Since
// epic 28.2, this.missing() (no own-class method) and this. inside an
// anonymous class (that class, not Repo) are calls_by_name name matches.
func TestJavaRefs_IndexedThroughTheRegisteredChunker(t *testing.T) {
	storage, mgr, dir := newRefIndex(t, "java")
	writePython(t, dir, "Repo.java", javaRefsFixture)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	// A class and its constructors share a name, so edges are keyed by chunk
	// type and name, and the two constructors' edges are pooled.
	ctx := context.Background()
	chunks, err := storage.List(ctx, semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := map[string][]string{}
	for _, c := range chunks {
		refs, err := storage.GetRefs(ctx, c.ID)
		if err != nil {
			t.Fatalf("GetRefs(%s): %v", c.Name, err)
		}
		key := c.Type.String() + " " + c.Name
		if got[key] == nil {
			got[key] = []string{}
		}
		for _, r := range refs {
			got[key] = append(got[key], string(r.RefType)+":"+r.RefName)
		}
		sort.Strings(got[key])
	}
	want := map[string][]string{
		// Top-level imports go to the file's first chunk, as in Python and
		// Rust: last segment, a static import names its member, a wildcard
		// names nothing. The class owns no call: compute() in the field
		// initialiser and boot() in the static block have no method.
		"struct Repo": {"imports:List", "imports:emptyList"},
		// this(0), super(n) and new Helper() name constructors.
		"method Repo": {"calls:init"},
		// get() is get itself; this.missing() has no own-class method; the
		// anonymous class's this.fetch() is not Repo's, so both are name
		// matches. The lambda's this.fetch() is Repo's.
		"method get":   {"calls:helper", "calls:this.fetch", "calls:this.fetch", "calls_by_name:fetch", "calls_by_name:missing"},
		"method fetch": {},
		// The clean-parse text window holding the file's top-level lines
		// (Epic 57 T2) is stored and owns no edge: its imports stay on the
		// first named chunk.
		"file Repo": {},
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

// javaRefStrings extracts refs with a bare JavaChunker and renders each as
// "chunk type:name".
func javaRefStrings(t *testing.T, src string) []string {
	t.Helper()
	c := NewJavaChunker()
	chunks, err := c.Chunk("A.java", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	refs, err := c.ExtractRefs("A.java", []byte(src), chunks)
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

// Defends recording this.f only when the caller's own class holds a method f:
// the resolver links this.f to any lone java chunk named f, so a this.f()
// served by a superclass, a nested class or another class in the file would
// otherwise gain a wrong callee. this. inside an anonymous or local class
// names that class; a lambda keeps the method's this. Every this.g() that
// writes no calls edge, and every other receiver, is a calls_by_name name
// match (epic 28.2), which the resolver never links.
func TestJavaRefs_ThisCallNeedsAMethodInTheCallersOwnClass(t *testing.T) {
	cases := map[string]string{
		"sameClass":  "class A {\n    void f() {\n        this.g();\n    }\n\n    void g() {}\n}\n",
		"otherClass": "class A {\n    void f() {\n        this.g();\n    }\n}\n\nclass B {\n    void g() {}\n}\n",
		"nested":     "class A {\n    void f() {\n        this.g();\n    }\n\n    class B {\n        void g() {}\n    }\n}\n",
		"anonymous":  "class A {\n    void f() {\n        new Runnable() {\n            public void run() {\n                this.g();\n            }\n        };\n    }\n\n    void g() {}\n}\n",
		"local":      "class A {\n    void f() {\n        class L {\n            void run() {\n                this.g();\n            }\n        }\n    }\n\n    void g() {}\n}\n",
		"lambda":     "class A {\n    void f() {\n        Runnable r = () -> {\n            this.g();\n        };\n    }\n\n    void g() {}\n}\n",
		"receivers":  "class A {\n    void f(A o) {\n        o.g();\n        super.g();\n        A.g();\n    }\n\n    void g() {}\n}\n",
	}
	want := map[string]string{
		"sameClass": "f calls:this.g", "lambda": "f calls:this.g",
		"otherClass": "f calls_by_name:g", "nested": "f calls_by_name:g",
		"anonymous": "f calls_by_name:g", "local": "f calls_by_name:g",
		"receivers": "f calls_by_name:g,f calls_by_name:g,f calls_by_name:g",
	}
	for name, src := range cases {
		if got := strings.Join(javaRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends the Java recursion exception (owner decision, 2026-12-03): a bare
// m() inside method m is the method calling itself, so it records no
// self-edge, unlike the shared rule where a bare m() inside method m names a
// free function. this.m() inside m is recursion by the shared rule.
func TestJavaRefs_BareSelfCallIsRecursion(t *testing.T) {
	cases := map[string]string{
		"bare":  "class A {\n    void m() {\n        m();\n    }\n}\n",
		"this":  "class A {\n    void m() {\n        this.m();\n    }\n}\n",
		"other": "class A {\n    void m() {\n        n();\n        this.n();\n    }\n\n    void n() {}\n}\n",
	}
	want := map[string]string{"bare": "", "this": "", "other": "m calls:n,m calls:this.n"}
	for name, src := range cases {
		if got := strings.Join(javaRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends import names matching Python and Rust: the last segment of the
// path, a static import named by its member, and nothing for a wildcard,
// static or not.
func TestJavaRefs_ImportNames(t *testing.T) {
	src := "import a.b.C;\nimport static a.b.C.member;\nimport a.b.*;\nimport static a.b.C.*;\nimport D;\n\nclass First {}\n"
	want := "First imports:C,First imports:member,First imports:D"
	if got := strings.Join(javaRefStrings(t, src), ","); got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
}

// Defends "nothing to attribute to": a file with an import but no chunk
// yields no edge and no error rather than an edge with an empty chunk ID.
func TestJavaRefs_NoOwnerYieldsNoEdge(t *testing.T) {
	refs, err := NewJavaChunker().ExtractRefs("A.java", []byte("import a.b.C;\n"), nil)
	if err != nil || len(refs) != 0 {
		t.Errorf("refs = %v, err = %v; want none", refs, err)
	}
}

// Defends against stale Java edges: an edit that removes a method's last call
// must leave it with none, through both a forced re-index and the incremental
// update.
func TestJavaRefs_EditDroppingLastCallClearsItsEdges(t *testing.T) {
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
			storage, mgr, dir := newRefIndex(t, "java")
			ctx := context.Background()

			writePython(t, dir, "A.java", "class A {\n    void a() {\n        b();\n    }\n\n    void b() {}\n}\n")
			if _, err := mgr.Index(ctx, dir, semantic.IndexOptions{}); err != nil {
				t.Fatalf("Index: %v", err)
			}
			if got := storedRefs(t, storage)["a"]; len(got) != 1 || got[0] != "calls:b" {
				t.Fatalf("precondition: a edges = %v, want [calls:b]", got)
			}

			writePython(t, dir, "A.java", "class A {\n    void a() {\n    }\n\n    void b() {}\n}\n")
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
// not become an edge, from the window or any other chunk, while the clean
// method keeps its own. The nameless class keeps line 8 in a window on both
// pinned parsers, and both still parse `bad(1)` there as a method_invocation
// (v0.13.4 inside the nameless class_declaration, v0.58.0 inside an ERROR
// block). The old fixture, `class Bad { void f() { bad(1) +; } }`, stopped
// doing so on v0.58.0, which recovers `f` as a named method (Epic 49 ledger
// row 7); it is kept in the test below.
func TestJavaRefs_NoEdgeFromAFallbackTextWindow(t *testing.T) {
	src := []byte("class Ok {\n    void ok() {\n        good();\n    }\n}\n\nimport a.B;\nclass { void f() { bad(1); } }\n")
	f := WithFallback(NewJavaChunker())
	chunks, err := f.Chunk("B.java", src)
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	for _, line := range []int{7, 8} {
		owner := innermostChunk(chunks, line)
		for _, c := range chunks {
			if c.ID == owner && c.Type != semantic.ChunkFile {
				t.Fatalf("precondition: line %d is in %s chunk %q, not a text window; the fixture no longer falls back there: %+v", line, c.Type, c.Name, chunks)
			}
		}
		if owner == "" {
			t.Fatalf("precondition: line %d is in no chunk: %+v", line, chunks)
		}
	}
	refs, err := f.ExtractRefs("B.java", src, chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	if len(refs) != 1 || refs[0].RefName != "good" {
		t.Errorf("refs = %+v, want only ok's call to good", refs)
	}
}

// Defends the edge rule for a broken file (Epic 49 ledger row 7, decided in
// T3): a call belongs to the named method chunk around it even when the file
// did not parse, as `f calls bad` already does on v0.13.4 for
// "class A { void f() { bad(1); } }\nclass B { void g( {"; only a text window
// owns nothing. v0.13.4 leaves `class Bad` below in a window, so `bad` gets no
// edge; v0.58.0 recovers `f` around the broken `+;` operand, and `bad(1)` is a
// call `f` really makes, so `f calls bad`. Either way the import in the window
// writes no edge.
func TestJavaRefs_CallInARecoveredMethodBelongsToIt(t *testing.T) {
	src := []byte("class Ok {\n    void ok() {\n        good();\n    }\n}\n\nimport a.B;\nclass Bad { void f() { bad(1) +; } }\n")
	f := WithFallback(NewJavaChunker())
	chunks, reason, err := f.ChunkWithFallback("B.java", src)
	if err != nil || reason != semantic.FallbackParseFailed {
		t.Fatalf("ChunkWithFallback: reason=%q err=%v, want parse_failed", reason, err)
	}
	var f8 *semantic.Chunk
	for i, c := range chunks {
		if c.Type == semantic.ChunkMethod && c.Name == "f" && c.StartLine <= 8 && c.EndLine >= 8 {
			f8 = &chunks[i]
		}
	}
	refs, err := f.ExtractRefs("B.java", src, chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	var got []string
	for _, r := range refs {
		owner := ""
		for _, c := range chunks {
			if c.ID == r.ChunkID {
				owner = c.Name
			}
		}
		got = append(got, owner+" "+string(r.RefType)+" "+r.RefName)
	}
	want := []string{"ok calls good"}
	if f8 != nil {
		want = append(want, "f calls bad")
	}
	if strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Errorf("refs = %q, want %q (f recovered as a chunk: %t)", got, want, f8 != nil)
	}
}
