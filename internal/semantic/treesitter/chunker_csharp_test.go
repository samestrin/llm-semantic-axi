package treesitter

import (
	"context"
	"errors"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/odvcencio/gotreesitter"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

func csharpFixture(t *testing.T) []semantic.Chunk {
	t.Helper()
	chunks, err := NewCSharpChunker().Chunk("sample.cs", readTestFile(t, "csharp", "sample.cs"))
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	return chunks
}

func TestCSharpChunker_Extensions(t *testing.T) {
	// The extension is the dispatcher's registry key; "cs" only. Without it
	// every .cs file is skipped and never indexed.
	got := NewCSharpChunker().SupportedExtensions()
	if len(got) != 1 || got[0] != "cs" {
		t.Errorf("SupportedExtensions() = %v, want [cs]", got)
	}
}

func TestCSharpChunker_NamesTypesAndLineRanges(t *testing.T) {
	// Defends the T3 "done when": namespaces (block and file-scoped), classes,
	// interfaces, structs, records and methods come back with the right name,
	// type and 1-based line range. An off-by-one here makes every search hit
	// open the wrong lines; a missing kind is code the index cannot find.
	chunks := csharpFixture(t)
	byKey := map[string]semantic.Chunk{}
	for _, c := range chunks {
		byKey[c.Name+"/"+c.Type.String()+"/"+strconv.Itoa(c.StartLine)] = c
	}

	// OrderService starts at its [Serializable] attribute (line 10), which is
	// part of the declaration. The file-scoped namespace runs from its own
	// line to the end of the file, as a block namespace runs to its brace.
	want := []struct {
		name       string
		typ        semantic.ChunkType
		start, end int
	}{
		{"Shop.Orders", semantic.ChunkFile, 3, 51},
		{"IRepository", semantic.ChunkInterface, 5, 8},
		{"Find", semantic.ChunkMethod, 7, 7},
		{"OrderService", semantic.ChunkStruct, 10, 36},
		{"OrderService", semantic.ChunkMethod, 15, 18},
		{"OrderService", semantic.ChunkMethod, 20, 20},
		{"Find", semantic.ChunkMethod, 22, 25},
		{"Cache", semantic.ChunkStruct, 29, 35},
		{"Clear", semantic.ChunkMethod, 31, 34},
		{"Money", semantic.ChunkStruct, 38, 43},
		{"Add", semantic.ChunkMethod, 42, 42},
		{"Order", semantic.ChunkStruct, 45, 48},
		{"IsFree", semantic.ChunkMethod, 47, 47},
		{"Status", semantic.ChunkStruct, 50, 50},
		{"Shop.Billing", semantic.ChunkFile, 53, 63},
		{"Invoice", semantic.ChunkStruct, 55, 55},
		{"Extensions", semantic.ChunkStruct, 57, 63},
		{"Shout", semantic.ChunkMethod, 59, 62},
	}
	for _, w := range want {
		c, ok := byKey[w.name+"/"+w.typ.String()+"/"+strconv.Itoa(w.start)]
		if !ok {
			t.Errorf("missing %s chunk %q at line %d in %v", w.typ, w.name, w.start, chunks)
			continue
		}
		if c.EndLine != w.end {
			t.Errorf("%q (%s) lines = %d-%d, want %d-%d", w.name, w.typ, c.StartLine, c.EndLine, w.start, w.end)
		}
	}
	if len(chunks) != len(want) {
		t.Errorf("got %d chunks, want %d: %v", len(chunks), len(want), chunks)
	}
}

func TestCSharpChunker_SignatureDropsAttributes(t *testing.T) {
	// [Serializable] opens the class's text. ExtractSignature alone would make
	// it the signature, which is what results display, and says nothing about
	// the class. The attribute must stay in the content.
	var svc semantic.Chunk
	for _, c := range csharpFixture(t) {
		if c.Name == "OrderService" && c.Type == semantic.ChunkStruct {
			svc = c
		}
	}
	if svc.Signature != "public class OrderService : IRepository" {
		t.Errorf("signature = %q", svc.Signature)
	}
	if !strings.HasPrefix(svc.Content, "[Serializable]") {
		t.Errorf("content lost its attribute: %q", svc.Content)
	}
}

func TestCSharpChunker_ChunkFields(t *testing.T) {
	// Every chunk must be storable: ID, language tag, path, valid line range.
	// Regenerating an ID after changing a range must retain its start column.
	for _, c := range csharpFixture(t) {
		if c.ID == "" || c.ID != c.GenerateID() || c.Language != "cs" || c.FilePath != "sample.cs" ||
			c.StartLine <= 0 || c.EndLine < c.StartLine || c.Content == "" || c.Signature == "" {
			t.Errorf("bad chunk: %+v", c)
		}
	}
}

func TestCSharpChunker_EmptySourceYieldsNoChunks(t *testing.T) {
	// Empty or declaration-free files are normal input: no error, no chunks.
	for _, src := range []string{"", "using System;\n"} {
		chunks, err := NewCSharpChunker().Chunk("E.cs", []byte(src))
		if err != nil || len(chunks) != 0 {
			t.Errorf("Chunk(%q) = %d chunks, err %v; want 0, nil", src, len(chunks), err)
		}
	}
}

func TestCSharpChunker_SyntaxErrorIsReported(t *testing.T) {
	// A broken file must return ErrParseTree so the fallback wrapper can window
	// it instead of the walk silently passing a partial file off as whole.
	_, err := NewCSharpChunker().Chunk("B.cs", []byte("class A { void f( { \n"))
	if !errors.Is(err, ErrParseTree) {
		t.Errorf("err = %v, want ErrParseTree", err)
	}
}

func TestCSharpChunker_TreeThatDroppedDeclarationsIsAParseError(t *testing.T) {
	// gotreesitter v0.13.4 parses this unclosed class into a tree with no
	// ERROR node that has lost `A` and `N` entirely, and leaks an internal
	// `_class_declaration_initializer` node in their place. TreeError trusts
	// HasError, so without the hidden-node guard the file indexes as a clean
	// parse with two declarations silently missing. v0.58.0 keeps `A` and `N`
	// and puts the unclosed class in an ERROR node; the guard itself is
	// exercised by the hand-built tree in the test below.
	src := "class A { }\nnamespace N { }\nclass E { void F(int x) { }\n"
	_, err := NewCSharpChunker().Chunk("D.cs", []byte(src))
	if !errors.Is(err, ErrParseTree) {
		t.Errorf("err = %v, want ErrParseTree", err)
	}

	// Through the wrapper, every line must still be indexed. Epic 49 ledger
	// row 5 (the chunks are better): v0.13.4 lost `A` and `N`, so lines 1-2
	// were only a text window; v0.58.0 returns both as named chunks (a
	// namespace is a file-type chunk by design) and windows the unclosed `E`.
	chunks, reason, err := WithFallback(NewCSharpChunker()).ChunkWithFallback("D.cs", []byte(src))
	if err != nil || reason == semantic.FallbackNone {
		t.Fatalf("ChunkWithFallback: reason=%q err=%v", reason, err)
	}
	want := []struct {
		typ   semantic.ChunkType
		name  string
		start int
		text  string
	}{
		{semantic.ChunkStruct, "A", 1, "class A { }"},
		{semantic.ChunkFile, "N", 2, "namespace N { }"},
		{semantic.ChunkFile, "D", 3, "class E { void F(int x) { }"},
	}
	if len(chunks) != len(want) {
		t.Fatalf("chunks = %+v, want `A`, `N` and a window for line 3", chunks)
	}
	for i, w := range want {
		c := chunks[i]
		if c.Type != w.typ || c.Name != w.name || c.StartLine != w.start || !strings.Contains(c.Content, w.text) {
			t.Errorf("chunk %d = %+v, want %s %q from line %d holding %q", i, c, w.typ, w.name, w.start, w.text)
		}
	}
}

// Defends Epic 49 ledger row 5: the hidden-node guard. gotreesitter v0.13.4
// recovers some unclosed declarations into a tree with no ERROR node that has
// lost earlier declarations and holds a hidden (underscore) grammar node in
// their place; the test above parses one. v0.58.0 leaks no hidden node for
// any input found (every prefix of three C# sources, about 3,700 parses), so
// on it that test no longer reaches the guard. This builds the leaked tree by
// hand, error-free as v0.13.4 produced it, so the guard runs on any parser:
// at the top level and inside a class body, the declaration the walk did find
// is kept and the tree is still a parse error. The last case is the nameless
// guard below at method level, which no parse found reaches: a method whose
// recovered node has no name field must not leave the file looking clean.
func TestCSharpChunker_HiddenNodeInAnErrorFreeTreeIsAParseError(t *testing.T) {
	c := NewCSharpChunker()
	sym := func(name string) gotreesitter.Symbol {
		s, ok := c.lang.SymbolByName(name)
		if !ok {
			t.Fatalf("grammar has no %s symbol", name)
		}
		return s
	}
	field := func(name string) gotreesitter.FieldID {
		f, ok := c.lang.FieldByName(name)
		if !ok {
			t.Fatalf("grammar has no %s field", name)
		}
		return f
	}
	token := func(name string, named bool, from, to uint32) *gotreesitter.Node {
		return gotreesitter.NewLeafNode(sym(name), named, from, to,
			gotreesitter.Point{Column: from}, gotreesitter.Point{Column: to})
	}
	leaf := func(name string, from, to uint32) *gotreesitter.Node { return token(name, true, from, to) }
	hidden := func(from, to uint32) *gotreesitter.Node {
		return gotreesitter.NewParentNode(sym("_class_declaration_initializer"), true,
			[]*gotreesitter.Node{leaf("identifier", from, to)}, []gotreesitter.FieldID{0}, 0)
	}
	// class is "class A { <body> }", its closing brace ending at byte end.
	class := func(end uint32, body ...*gotreesitter.Node) *gotreesitter.Node {
		braces := append(append([]*gotreesitter.Node{token("{", false, 8, 9)}, body...), token("}", false, end-1, end))
		list := gotreesitter.NewParentNode(sym("declaration_list"), true, braces, make([]gotreesitter.FieldID, len(braces)), 0)
		return gotreesitter.NewParentNode(sym("class_declaration"), true,
			[]*gotreesitter.Node{token("class", false, 0, 5), leaf("identifier", 6, 7), list},
			[]gotreesitter.FieldID{0, field("name"), 0}, 0)
	}

	cases := map[string]struct {
		src, want string
		root      func() []*gotreesitter.Node
	}{
		// "class A { }" kept, the unclosed "class E {" leaked in place.
		"top level": {"class A { }class E {", "hidden node _class_declaration_initializer", func() []*gotreesitter.Node {
			return []*gotreesitter.Node{class(11), hidden(17, 18)}
		}},
		// The leak is one level down, in A's body.
		"class body": {"class A { class E { }", "hidden node _class_declaration_initializer", func() []*gotreesitter.Node {
			return []*gotreesitter.Node{class(21, hidden(16, 17))}
		}},
		// "void F() { }" in A's body, its identifier not marked as the name.
		"nameless method": {"class A { void F() { } }", "nameless method_declaration", func() []*gotreesitter.Node {
			method := gotreesitter.NewParentNode(sym("method_declaration"), true,
				[]*gotreesitter.Node{leaf("identifier", 15, 16), token("(", false, 16, 17), token(")", false, 17, 18)},
				make([]gotreesitter.FieldID, 3), 0)
			return []*gotreesitter.Node{class(24, method)}
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			kids := tc.root()
			root := gotreesitter.NewParentNode(sym("compilation_unit"), true, kids, make([]gotreesitter.FieldID, len(kids)), 0)
			tree := gotreesitter.NewTree(root, []byte(tc.src), c.lang)
			defer tree.Release()
			if err := TreeError(tree); err != nil {
				t.Fatalf("precondition: the built tree must look clean to TreeError, got %v", err)
			}

			chunks, err := c.chunkTree(tree, []byte(tc.src), "D.cs")
			if !errors.Is(err, ErrParseTree) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want ErrParseTree naming %q", err, tc.want)
			}
			if len(chunks) != 1 || chunks[0].Name != "A" {
				t.Errorf("chunks = %+v, want the declaration the walk found, `A`", chunks)
			}
		})
	}
}

// Defends "a file never drops silently" against a C# tree that claims to be
// clean (Epic 49 T3, found while fixing the ledger; not one of its rows).
// For a dangling operator inside a method, gotreesitter v0.58.0 returns a tree
// with no ERROR node whose recovered declarations carry no field names, and
// v0.13.4 does the same for an empty initialiser. The name guard then drops
// every declaration, TreeError sees nothing wrong, and the file indexed as zero
// chunks with no fallback reported. Each source here does that on one of the
// two parsers; each must come back as a parse failure with every nonblank
// line in a chunk.
func TestCSharpChunker_DeclarationWithNoNameIsAParseError(t *testing.T) {
	for _, src := range []string{
		"class A { void F() { Bad(1) +; } }\n",
		"class A { void F() { Bad(1); } void G() { X() +; } }\n",
		"class A {\n  void F() {\n    Bad(1);\n    int x = ;\n  }\n}\n",
	} {
		if _, err := NewCSharpChunker().Chunk("D.cs", []byte(src)); !errors.Is(err, ErrParseTree) {
			t.Errorf("%q: err = %v, want ErrParseTree", src, err)
		}
		chunks, reason, err := WithFallback(NewCSharpChunker()).ChunkWithFallback("D.cs", []byte(src))
		if err != nil || reason != semantic.FallbackParseFailed {
			t.Errorf("%q: reason=%q err=%v, want parse_failed", src, reason, err)
		}
		covered := map[int]bool{}
		for _, c := range chunks {
			for l := c.StartLine; l <= c.EndLine; l++ {
				covered[l] = true
			}
		}
		for i, line := range strings.Split(src, "\n") {
			if strings.TrimSpace(line) != "" && !covered[i+1] {
				t.Errorf("%q: line %d %q is in no chunk: %+v", src, i+1, line, chunks)
			}
		}
	}
}

func TestCSharpChunker_NamelessDeclarationIsDropped(t *testing.T) {
	// The name guard: a node without a name field must not become a chunk.
	c := NewCSharpChunker()
	src := []byte("using System;\n")
	tree, err := ParseSource(src, c.lang)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Release()
	var out []semantic.Chunk
	c.extract(tree.RootNode(), src, "a.cs", &out, semantic.ChunkStruct)
	if len(out) != 0 {
		t.Errorf("emitted chunks for nameless nodes: %+v", out)
	}
}

// csharpRefsFixture covers each shape epic 28 T2 names: using directives (a
// plain one, an alias, a using static, a global using, a generic alias, one
// inside a block namespace), bare and this. calls from a method, a
// constructor and a local function, calls inside a lambda and an anonymous
// method (both keep this), recursion, and the calls no chunked callable holds:
// a property accessor, an expression-bodied property and a field initialiser.
const csharpRefsFixture = `using System.Text;
using SB = System.Text.StringBuilder;
using static System.Math;
global using Shop.Core;
using L = System.Collections.Generic.List<int>;

namespace Shop
{
    using Shop.Data;

    public class Repo : Base
    {
        private int _seed = Seed();

        public Repo() : this(1)
        {
            Init();
        }

        public Repo(int n) : base(n)
        {
            this.Load();
        }

        public int Size
        {
            get { return Measure(); }
            set { Store(value); }
        }

        public int Count => Tally();

        public void Load()
        {
            Load();
            this.Load();
            Fetch<int>();
            this.Save();
            this.Missing();
            new Widget();
            base.Load();
            other.Save();
            nameof(Save);
            Action a = delegate { this.Save(); };
            Func<int> f = () => Helper();
            Local();

            void Local()
            {
                Local();
                this.Save();
                Deep();
            }
        }

        public void Save() { }
    }
}
`

// csharpStoredRefs is storedRefs keyed by "type name", with the edges of
// same-named chunks (a class and its constructors share a name) merged
// under their type.
func csharpStoredRefs(t *testing.T, storage *semantic.SQLiteStorage) map[string][]string {
	t.Helper()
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
	return got
}

// csharpRefStrings extracts refs through the registered C# chunker's inner
// extractor and renders each as "chunk type:name", sorted.
func csharpRefStrings(t *testing.T, src string) []string {
	t.Helper()
	var c semantic.Chunker = NewCSharpChunker()
	re, ok := c.(semantic.RefExtractor)
	if !ok {
		t.Fatalf("%T does not extract refs", c)
	}
	chunks, err := c.Chunk("m.cs", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	refs, err := re.ExtractRefs("m.cs", []byte(src), chunks)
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
	sort.Strings(got)
	return got
}

// Defends the epic 28 T2 success line: a C# file indexed the way the CLI
// indexes it (through the registered, Fallback-wrapped chunker) stores call
// and import edges. Before T2 CSharpChunker had no ExtractRefs, so callers and
// refs answered "not indexed for edges" for every C# repo. It also pins each
// no-edge rule, because the resolver links a call on its last name alone and a
// wrong edge is worse than none:
//   - new Widget(), : this(1) and : base(n) are constructor calls, no edge;
//   - this.Missing() names no method of Repo, base.Load() and other.Save()
//     name another object's method: no calls edge, only a calls_by_name name
//     match (epic 28.2), which the resolver never links;
//   - nameof(Save) is an operator, not a call;
//   - Load() and this.Load() inside Load are recursion (owner decision
//     2026-12-03: a bare m() inside method m is the method itself), and so is
//     Local() inside Local;
//   - a call in a property accessor (Measure, Store), an expression-bodied
//     property (Tally) or a field initialiser (Seed) records none: accessors
//     and properties are not chunks, and attributing their calls to the class
//     would make Repo a caller of everything.
//
// Calls inside the lambda and the anonymous method belong to Load and keep
// this; calls inside the local function belong to Local, its own chunk.
func TestCSharpRefs_IndexedThroughTheRegisteredChunker(t *testing.T) {
	storage, mgr, dir := newRefIndex(t, "cs")
	writePython(t, dir, "repo.cs", csharpRefsFixture)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	got := csharpStoredRefs(t, storage)
	want := map[string][]string{
		// The namespace is a file chunk and owns nothing; every using, the
		// one inside the namespace included, goes to the first chunk that
		// can own an edge, as GoChunker does. Each is named by its last
		// segment, aliases ignored.
		"file Shop":   {},
		"struct Repo": {"imports:Core", "imports:Data", "imports:List", "imports:Math", "imports:StringBuilder", "imports:Text"},
		// Both constructors: Init() from one, this.Load() from the other.
		"method Repo":    {"calls:Init", "calls:this.Load"},
		"method Load":    {"calls:Fetch", "calls:Helper", "calls:Local", "calls:this.Save", "calls:this.Save", "calls_by_name:Load", "calls_by_name:Missing", "calls_by_name:Save"},
		"function Local": {"calls:Deep", "calls:this.Save"},
		"method Save":    {},
		// The clean-parse text window holding the usings above the namespace
		// (Epic 57 T2) is stored and owns no edge: they stay on Repo.
		"file repo": {},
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

// Defends where each constructor's calls land. storedRefs keys by name, so
// the two Repo constructors and the Repo class share a key there; this reads
// the edges per chunk instead. Init() belongs to the parameterless
// constructor, this.Load() to the other, and the class owns only imports.
func TestCSharpRefs_ConstructorCallsBelongToTheirConstructor(t *testing.T) {
	src := "class Repo\n{\n    Repo() : this(1)\n    {\n        Init();\n    }\n\n    Repo(int n) : base(n)\n    {\n        this.Load();\n        new Repo();\n    }\n\n    void Load() { }\n}\n"
	var c semantic.Chunker = NewCSharpChunker()
	re, ok := c.(semantic.RefExtractor)
	if !ok {
		t.Fatalf("%T does not extract refs", c)
	}
	chunks, err := c.Chunk("c.cs", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	refs, err := re.ExtractRefs("c.cs", []byte(src), chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	byID := map[string]semantic.Chunk{}
	for _, ch := range chunks {
		byID[ch.ID] = ch
	}
	var got []string
	for _, r := range refs {
		ch := byID[r.ChunkID]
		got = append(got, ch.Type.String()+" "+ch.Name+"@"+strconv.Itoa(ch.StartLine)+" "+string(r.RefType)+":"+r.RefName)
	}
	sort.Strings(got)
	want := "method Repo@3 calls:Init,method Repo@8 calls:this.Load"
	if strings.Join(got, ",") != want {
		t.Errorf("refs = %v, want %s", got, want)
	}
}

// Defends the own-class check on this.F(): the resolver links this.F to any
// lone cs chunk named F, so this.F() is recorded only when the caller's own
// class holds a method F. A nested class's method does not count for the
// outer class, nor the outer's for the nested one, and a method declared in
// another class of the same file does not count at all. Each such this.F()
// is a calls_by_name name match instead (epic 28.2).
func TestCSharpRefs_ThisCallNeedsAMethodOfTheCallersOwnClass(t *testing.T) {
	src := `class Outer
{
    void Run()
    {
        this.Inner();
        this.Other();
        this.Own();
    }

    void Own() { }

    class Nested
    {
        void Inner() { }

        void Go()
        {
            this.Own();
            this.Inner();
        }
    }
}

class Elsewhere
{
    void Other() { }
}
`
	got := strings.Join(csharpRefStrings(t, src), ",")
	if want := "Go calls:this.Inner,Go calls_by_name:Own,Run calls:this.Own,Run calls_by_name:Inner,Run calls_by_name:Other"; got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
}

// Defends against stale C# edges: an edit that removes a method's last call
// must leave it with none, through both the full index and the incremental
// update.
func TestCSharpRefs_EditDroppingLastCallClearsItsEdges(t *testing.T) {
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
			storage, mgr, dir := newRefIndex(t, "cs")
			ctx := context.Background()

			writePython(t, dir, "a.cs", "class C\n{\n    void A()\n    {\n        B();\n    }\n\n    void B() { }\n}\n")
			if _, err := mgr.Index(ctx, dir, semantic.IndexOptions{}); err != nil {
				t.Fatalf("Index: %v", err)
			}
			if got := storedRefs(t, storage)["A"]; len(got) != 1 || got[0] != "calls:B" {
				t.Fatalf("precondition: A edges = %v, want [calls:B]", got)
			}

			writePython(t, dir, "a.cs", "class C\n{\n    void A()\n    {\n    }\n\n    void B() { }\n}\n")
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

// Defends "a wrong edge is worse than none" for C# that does not parse: the
// fallback windows the lines around the error, and neither a call nor a using
// the grammar still found there may become an edge from that window or land
// on the file's first chunk, while the clean method keeps its own call.
func TestCSharpRefs_NoEdgeFromAFallbackTextWindow(t *testing.T) {
	src := []byte("class Ok\n{\n    void Run()\n    {\n        Good();\n    }\n}\n\nusing Late.Thing;\nBad();\nclass Broken { void F( { Worse(); \n")
	fb := WithFallback(NewCSharpChunker())
	chunks, reason, err := fb.ChunkWithFallback("b.cs", src)
	if err != nil {
		t.Fatalf("ChunkWithFallback: %v", err)
	}
	if reason != semantic.FallbackParseFailed {
		t.Fatalf("reason = %q, want a parse failure: the fixture must exercise the fallback", reason)
	}
	windowed := false
	for _, c := range chunks {
		if c.Type == semantic.ChunkFile && c.StartLine <= 9 && c.EndLine >= 10 {
			windowed = true
		}
	}
	if !windowed {
		t.Fatalf("precondition: no text window covers lines 9-10: %+v", chunks)
	}
	refs, err := fb.ExtractRefs("b.cs", src, chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	if len(refs) != 1 || refs[0].RefName != "Good" {
		t.Errorf("refs = %+v, want only Run's call to Good", refs)
	}
}

// Defends the using rule: each directive is named by its last segment, so an
// alias names its target, not the alias; a using static names its type; a
// global:: qualifier is not a segment. A file with no chunk to own them
// records nothing, as for Python and Rust.
func TestCSharpRefs_UsingDirectives(t *testing.T) {
	src := "using System;\nusing B = A.Bee;\nusing static A.Cee;\nusing global::Foo.Dee;\nusing E = global::Eee;\n\nclass C { }\n"
	want := "C imports:Bee,C imports:Cee,C imports:Dee,C imports:Eee,C imports:System"
	if got := strings.Join(csharpRefStrings(t, src), ","); got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
	if got := csharpRefStrings(t, "using System;\n"); len(got) != 0 {
		t.Errorf("a file of usings alone recorded %v, want none", got)
	}
}

// Defends the two same-file Roslyn call edges lost with gotreesitter v0.58.0.
// These are the pinned declarations and invocations. A same-named method in the
// asynchronous provider must not make the synchronous class's direct calls
// ambiguous or capture either resolved edge.
func TestCSharpRefs_RoslynFixMethodReturnTypeCallers(t *testing.T) {
	src := `internal sealed class CSharpMakeMethodSynchronousCodeFixProvider() : AbstractMakeMethodSynchronousCodeFixProvider
{
    private static SyntaxNode FixMethod(IMethodSymbol methodSymbol, MethodDeclarationSyntax method, KnownTaskTypes knownTypes)
    {
        var newReturnType = FixMethodReturnType(methodSymbol, method.ReturnType, knownTypes);
        return RemoveAsyncModifierHelpers.WithoutAsyncModifier(method, newReturnType);
    }

    private static SyntaxNode FixLocalFunction(IMethodSymbol methodSymbol, LocalFunctionStatementSyntax localFunction, KnownTaskTypes knownTypes)
    {
        var newReturnType = FixMethodReturnType(methodSymbol, localFunction.ReturnType, knownTypes);
        return RemoveAsyncModifierHelpers.WithoutAsyncModifier(localFunction, newReturnType);
    }

    private static TypeSyntax FixMethodReturnType(IMethodSymbol methodSymbol, TypeSyntax returnTypeSyntax, KnownTaskTypes knownTypes)
    {
        return returnTypeSyntax;
    }
}
`
	got := strings.Join(csharpRefStrings(t, src), ",")
	want := "FixLocalFunction calls:FixMethodReturnType,FixLocalFunction calls_by_name:WithoutAsyncModifier,FixMethod calls:FixMethodReturnType,FixMethod calls_by_name:WithoutAsyncModifier"
	if got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}

	storage, mgr, dir := newRefIndex(t, "cs")
	writePython(t, dir, "sync.cs", src)
	writePython(t, dir, "async.cs", `internal sealed class CSharpMakeMethodAsynchronousCodeFixProvider
{
    private static TypeSyntax FixMethodReturnType(IMethodSymbol methodSymbol, TypeSyntax returnTypeSyntax, KnownTaskTypes knownTypes)
    {
        return returnTypeSyntax;
    }
}
`)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}
	chunks, err := storage.List(context.Background(), semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, ch := range chunks {
		if ch.Name != "FixMethodReturnType" || filepath.Base(ch.FilePath) != "sync.cs" {
			continue
		}
		callers, err := storage.GetCallers(context.Background(), ch.ID)
		if err != nil {
			t.Fatalf("GetCallers: %v", err)
		}
		if len(callers) != 2 {
			t.Errorf("FixMethodReturnType has %d resolved callers, want FixMethod and FixLocalFunction: %+v", len(callers), callers)
		}
		return
	}
	t.Fatal("same-file FixMethodReturnType chunk was not indexed")
}

// Defends the no-guessing boundary of same-type C# resolution: overloads are
// multiple eligible methods in the caller's type, so restoring a direct call
// must not pick one by chunk ID or declaration order.
func TestCSharpRefs_SameTypeOverloadsStayUnresolved(t *testing.T) {
	storage, mgr, dir := newRefIndex(t, "cs")
	writePython(t, dir, "overloads.cs", `class C
{
    void Run()
    {
        F(1);
    }

    void F(int value) { }
    void F(string value) { }
}
`)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}
	if edges := csharpStoredRefs(t, storage)["method Run"]; len(edges) != 1 || edges[0] != "calls:F" {
		t.Fatalf("Run edges = %v, want its raw F call", edges)
	}
	chunks, err := storage.List(context.Background(), semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	overloads := 0
	for _, ch := range chunks {
		if ch.Name != "F" {
			continue
		}
		overloads++
		callers, err := storage.GetCallers(context.Background(), ch.ID)
		if err != nil {
			t.Fatalf("GetCallers: %v", err)
		}
		if len(callers) != 0 {
			t.Errorf("overload %s resolved callers %+v, want none while the call is ambiguous", ch.ID, callers)
		}
	}
	if overloads != 2 {
		t.Fatalf("indexed %d F overloads, want both fixture declarations", overloads)
	}
}

// Defends C# lexical type scope in all directions: an outer method cannot call
// a nested or sibling type's method by its bare name, a nested method cannot
// call its outer type's method that way, and a nested constructor is not a bare
// method target. An external same-named method keeps global resolution ambiguous
// so these cases exercise the scoped fallback rather than the original pass.
func TestCSharpRefs_CallsDoNotCrossTypeNesting(t *testing.T) {
	cases := map[string]struct {
		src, other, caller string
		edges, targets     []string
	}{
		"outer to nested and constructor": {
			src: `class Outer
{
    void Run()
    {
        F();
        C();
    }

    class Nested
    {
        void F() { }
    }

    class C
    {
        C() { }
    }
}
`,
			other:   "class Elsewhere { void F() { } void C() { } }\n",
			caller:  "Run",
			edges:   []string{"calls:C", "calls:F"},
			targets: []string{"F", "C"},
		},
		"nested to outer": {
			src: `class Outer
{
    void H() { }

    class Nested
    {
        void Go()
        {
            H();
        }
    }
}
`,
			other:   "class Elsewhere { void H() { } }\n",
			caller:  "Go",
			edges:   []string{"calls:H"},
			targets: []string{"H"},
		},
		"sibling nested types": {
			src: `class Outer
{
    class Left
    {
        void Go()
        {
            F();
        }
    }

    class Right
    {
        void F() { }
    }
}
`,
			other:   "class Elsewhere { void F() { } }\n",
			caller:  "Go",
			edges:   []string{"calls:F"},
			targets: []string{"F"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			storage, mgr, dir := newRefIndex(t, "cs")
			writePython(t, dir, "a.cs", tc.src)
			writePython(t, dir, "other.cs", tc.other)
			if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
				t.Fatalf("Index: %v", err)
			}
			got := csharpStoredRefs(t, storage)["method "+tc.caller]
			if strings.Join(got, ",") != strings.Join(tc.edges, ",") {
				t.Fatalf("%s edges = %v, want raw calls %v", tc.caller, got, tc.edges)
			}
			chunks, err := storage.List(context.Background(), semantic.ListOptions{})
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			for _, ch := range chunks {
				for _, target := range tc.targets {
					if ch.Name != target {
						continue
					}
					callers, err := storage.GetCallers(context.Background(), ch.ID)
					if err != nil {
						t.Fatalf("GetCallers: %v", err)
					}
					if len(callers) != 0 {
						t.Errorf("%s at %s:%d resolved callers %+v, want none across type scopes", ch.Name, ch.FilePath, ch.StartLine, callers)
					}
				}
			}
		})
	}
}
