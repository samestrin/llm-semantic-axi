package treesitter

import (
	"sort"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// byNameRefStrings extracts refs with c and renders each as "chunk type:name",
// with "@receiver" after a calls_by_name name, sorted.
func byNameRefStrings(t *testing.T, c semantic.Chunker, path, src string) []string {
	t.Helper()
	re, ok := c.(semantic.RefExtractor)
	if !ok {
		t.Fatalf("%T does not extract refs", c)
	}
	chunks, err := c.Chunk(path, []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	refs, err := re.ExtractRefs(path, []byte(src), chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	names := map[string]string{}
	for _, ch := range chunks {
		names[ch.ID] = ch.Name
	}
	got := []string{}
	for _, r := range refs {
		s := names[r.ChunkID] + " " + string(r.RefType) + ":" + r.RefName
		if r.RefType == semantic.RefCallsByName {
			s += "@" + r.Receiver
		} else if r.Receiver != "" {
			t.Errorf("%s ref %q carries receiver %q", r.RefType, r.RefName, r.Receiver)
		}
		got = append(got, s)
	}
	sort.Strings(got)
	return got
}

// Defends the epic 28.2 T3 success line for Java: obj.f() is a call through
// another object, so it writes exactly one calls_by_name (the name and the
// receiver as written) and no calls edge, which the resolver would link to
// any lone chunk named f.
func TestJavaRefs_ReceiverCallIsANameMatch(t *testing.T) {
	src := "class A {\n    void caller(B obj) {\n        obj.f();\n    }\n}\n\nclass B {\n    void f() {}\n}\n"
	want := "caller calls_by_name:f@obj"
	if got := strings.Join(byNameRefStrings(t, NewJavaChunker(), "A.java", src), ","); got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
}

// Defends the epic 28.2 T3 success line for C#, as for Java.
func TestCSharpRefs_ReceiverCallIsANameMatch(t *testing.T) {
	src := "class A {\n    void Caller(B obj) {\n        obj.F();\n    }\n}\n\nclass B {\n    void F() {}\n}\n"
	want := "Caller calls_by_name:F@obj"
	if got := strings.Join(byNameRefStrings(t, NewCSharpChunker(), "m.cs", src), ","); got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
}

// Defends the epic 28.2 T3 success line for Kotlin, as for Java.
func TestKotlinRefs_ReceiverCallIsANameMatch(t *testing.T) {
	src := "class A {\n    fun caller(obj: B) {\n        obj.f()\n    }\n}\n\nclass B {\n    fun f() {}\n}\n"
	want := "caller calls_by_name:f@obj"
	if got := strings.Join(byNameRefStrings(t, NewKotlinChunker(), "M.kt", src), ","); got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
}

// Defends the receiver shapes each grammar writes and the cases that stay as
// they were: a chained or static receiver keeps its full text, a generic call
// is named without its type arguments, a this.f() that writes no calls edge
// (no such method in the caller's own class, or this names another class) is
// a name match through this, while this.m() inside m stays recursion and a
// bare call stays a calls edge. A receiver split over lines is joined onto
// one, so a callers row stays one line.
func TestJVMRefs_ReceiverShapes(t *testing.T) {
	cases := []struct {
		name string
		c    semantic.Chunker
		path string
		src  string
		want string
	}{
		{"java", NewJavaChunker(), "A.java",
			"class A {\n    void f(A o) {\n        a.b().g();\n        A.s();\n        x.<T>h();\n        super.k();\n        this.missing();\n        this.f();\n        o.f();\n        bare();\n        o\n            .chain()\n            .end();\n    }\n}\n",
			"f calls:bare,f calls_by_name:b@a,f calls_by_name:chain@o,f calls_by_name:end@o.chain(),f calls_by_name:f@o,f calls_by_name:g@a.b(),f calls_by_name:h@x,f calls_by_name:k@super,f calls_by_name:missing@this,f calls_by_name:s@A"},
		{"java anonymous this", NewJavaChunker(), "A.java",
			"class A {\n    void f() {\n        new Runnable() {\n            public void run() {\n                this.g();\n            }\n        };\n    }\n\n    void g() {}\n}\n",
			"f calls_by_name:g@this"},
		{"csharp", NewCSharpChunker(), "m.cs",
			"class A {\n    void F(A o) {\n        a?.G();\n        A.B.H<int>();\n        base.K();\n        this.Missing();\n        this.F();\n        o.F();\n        Bare();\n        o\n            .Chain()\n            .End();\n    }\n}\n",
			"F calls:Bare,F calls_by_name:Chain@o,F calls_by_name:End@o.Chain(),F calls_by_name:F@o,F calls_by_name:G@a,F calls_by_name:H@A.B,F calls_by_name:K@base,F calls_by_name:Missing@this"},
		{"kotlin", NewKotlinChunker(), "M.kt",
			"class A {\n    fun f(o: A) {\n        a?.g()\n        a.b.h()\n        this@A.k()\n        super.m()\n        this.missing()\n        this.f()\n        o.f()\n        bare()\n        o\n            .chain()\n            .end()\n    }\n}\n",
			"f calls:bare,f calls_by_name:chain@o,f calls_by_name:end@o.chain(),f calls_by_name:f@o,f calls_by_name:g@a,f calls_by_name:h@a.b,f calls_by_name:k@this@A,f calls_by_name:m@super,f calls_by_name:missing@this"},
		{"kotlin rebound this", NewKotlinChunker(), "M.kt",
			"class A {\n    fun f() {\n        with(x) {\n            this.g()\n        }\n    }\n\n    fun g() {}\n}\n",
			"f calls:with,f calls_by_name:g@this"},
		// Review of PR #267: a space before the . is legal C#, and must not
		// leak into the receiver, turn this.Save() into a name match, or
		// let this.F() inside F escape the recursion rule.
		{"csharp spaced member access", NewCSharpChunker(), "m.cs",
			"class A {\n    void F(A obj) {\n        this .Save();\n        obj .Save();\n        this .F();\n    }\n\n    void Save() {}\n}\n",
			"F calls:this.Save,F calls_by_name:Save@obj"},
		// Review of PR #267: where this is rebound it names another object,
		// so this.f() inside f is a call through that object, not recursion.
		{"kotlin rebound this.f inside f", NewKotlinChunker(), "M.kt",
			"class A {\n    fun f() {\n        with(x) {\n            this.f()\n        }\n    }\n}\n\nclass B {\n    fun f() {}\n}\n",
			"f calls:with,f calls_by_name:f@this"},
		{"java anonymous this.f inside f", NewJavaChunker(), "A.java",
			"class A {\n    void f() {\n        new B() {\n            void run() {\n                this.f();\n            }\n        };\n    }\n}\n\nclass B {\n    void f() {}\n}\n",
			"f calls_by_name:f@this"},
	}
	for _, tc := range cases {
		if got := strings.Join(byNameRefStrings(t, tc.c, tc.path, tc.src), ","); got != tc.want {
			t.Errorf("%s: refs =\n  %q\nwant\n  %q", tc.name, got, tc.want)
		}
	}
}

// Defends that a receiver call outside any function writes nothing, as a bare
// call there does: a class spans its members, so a call in a field
// initialiser would otherwise make the class a name-match caller.
func TestJVMRefs_ReceiverCallOutsideAFunctionWritesNothing(t *testing.T) {
	cases := []struct {
		name string
		c    semantic.Chunker
		path string
		src  string
	}{
		{"java", NewJavaChunker(), "A.java", "class A {\n    int x = o.size();\n}\n"},
		{"csharp", NewCSharpChunker(), "m.cs", "class A {\n    int X = o.Size();\n}\n"},
		{"kotlin", NewKotlinChunker(), "M.kt", "class A {\n    val x = o.size()\n}\n"},
	}
	for _, tc := range cases {
		if got := byNameRefStrings(t, tc.c, tc.path, tc.src); len(got) != 0 {
			t.Errorf("%s: refs = %q, want none", tc.name, got)
		}
	}
}
