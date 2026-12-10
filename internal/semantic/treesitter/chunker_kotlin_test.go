package treesitter

import (
	"errors"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/odvcencio/gotreesitter"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// ktChunk is the part of a chunk the line-range tests compare.
type ktChunk struct {
	Name       string
	Type       semantic.ChunkType
	Start, End int
}

func ktChunks(chunks []semantic.Chunk) []string {
	out := make([]string, 0, len(chunks))
	for _, c := range chunks {
		out = append(out, ktChunk{c.Name, c.Type, c.StartLine, c.EndLine}.key())
	}
	sort.Strings(out)
	return out
}

func (c ktChunk) key() string {
	return c.Name + " " + c.Type.String() + " " + strconv.Itoa(c.Start) + "-" + strconv.Itoa(c.End)
}

func assertKotlinChunks(t *testing.T, chunks []semantic.Chunk, want []ktChunk) {
	t.Helper()
	wantKeys := make([]string, 0, len(want))
	for _, w := range want {
		wantKeys = append(wantKeys, w.key())
	}
	sort.Strings(wantKeys)
	got := ktChunks(chunks)
	if strings.Join(got, "\n") != strings.Join(wantKeys, "\n") {
		t.Errorf("chunks differ\n got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(wantKeys, "\n  "))
	}
}

// ktSampleChunks is every chunk testdata/kotlin/sample.kt must produce, with
// the lines it spans in that file.
var ktSampleChunks = []ktChunk{
	{"Shape", semantic.ChunkInterface, 5, 7},
	{"area", semantic.ChunkMethod, 6, 6},
	{"Circle", semantic.ChunkStruct, 9, 24},
	{"Circle", semantic.ChunkMethod, 11, 11},
	{"area", semantic.ChunkMethod, 13, 15},
	{"Factory", semantic.ChunkStruct, 17, 19},
	{"unit", semantic.ChunkMethod, 18, 18},
	{"Inner", semantic.ChunkStruct, 21, 23},
	{"run", semantic.ChunkMethod, 22, 22},
	{"Registry", semantic.ChunkStruct, 26, 30},
	{"register", semantic.ChunkMethod, 27, 29},
	{"Color", semantic.ChunkStruct, 32, 36},
	{"lower", semantic.ChunkMethod, 35, 35},
	{"Point", semantic.ChunkStruct, 38, 38},
	{"Action", semantic.ChunkInterface, 40, 42},
	{"invoke", semantic.ChunkMethod, 41, 41},
	{"topLevel", semantic.ChunkFunction, 44, 46},
	{"shout", semantic.ChunkFunction, 48, 48},
	{"Expr", semantic.ChunkStruct, 50, 56},
	{"Zero", semantic.ChunkStruct, 51, 51},
	{"Companion", semantic.ChunkStruct, 52, 55},
	{"zero", semantic.ChunkMethod, 53, 54},
}

func TestKotlinChunker_Extensions(t *testing.T) {
	// The extensions are the dispatcher's registry keys: a .kts script must
	// reach this chunker as well as a .kt file, and nothing else may.
	got := NewKotlinChunker().SupportedExtensions()
	if strings.Join(got, ",") != "kt,kts" {
		t.Errorf("SupportedExtensions() = %v, want [kt kts]", got)
	}
}

func TestKotlinChunker_SampleNamesTypesAndLineRanges(t *testing.T) {
	// Defends the task's "done when": classes, objects, interfaces and
	// functions each come back with the right name, type and 1-based line
	// range, and nothing else is emitted. An off-by-one here makes every search
	// hit open the wrong lines.
	chunks, err := NewKotlinChunker().Chunk("sample.kt", readTestFile(t, "kotlin", "sample.kt"))
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	assertKotlinChunks(t, chunks, ktSampleChunks)
}

func TestKotlinChunker_ScriptFile(t *testing.T) {
	// A .kts script mixes declarations with top-level statements. The
	// declarations must still be chunked; the statements are not declarations
	// and must not become nameless chunks.
	chunks, err := NewKotlinChunker().Chunk("script.kts", readTestFile(t, "kotlin", "script.kts"))
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	assertKotlinChunks(t, chunks, []ktChunk{
		{"greet", semantic.ChunkFunction, 5, 7},
		{"Helper", semantic.ChunkStruct, 9, 11},
		{"help", semantic.ChunkMethod, 10, 10},
		{"Config", semantic.ChunkStruct, 13, 15},
	})
}

func TestKotlinChunker_TopLevelObjectWithoutModifiers(t *testing.T) {
	// The bundled grammar parses a bare top-level `object Name { ... }` as an
	// infix expression (`object` `Name` `{ lambda }`), not as an
	// object_declaration. Without handling that shape the most common Kotlin
	// singleton silently vanishes from the index while the file reports as
	// parsed. A modifier (`private object`) parses normally; both must chunk.
	src := []byte("object Bare {\n    fun a() {}\n}\n\nprivate object Hidden {\n    fun b() {}\n}\n")
	chunks, err := NewKotlinChunker().Chunk("o.kt", src)
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	assertKotlinChunks(t, chunks, []ktChunk{
		{"Bare", semantic.ChunkStruct, 1, 3},
		{"a", semantic.ChunkMethod, 2, 2},
		{"Hidden", semantic.ChunkStruct, 5, 7},
		{"b", semantic.ChunkMethod, 6, 6},
	})
}

func TestKotlinChunker_InfixExpressionThatIsNotAnObjectIsIgnored(t *testing.T) {
	// The object workaround keys on the exact `object Name {}` shape. Each
	// line below is an infix expression that is not that shape, and each would
	// become a bogus chunk named after its operator or operand if one guard in
	// extractBareObject were dropped:
	//   - `a to b`, `x shl 3`, `x to {}`: the left operand is not `object`;
	//     `x to {}` has the lambda on the right, so only that check stops it.
	//   - `object {} to {}`: an anonymous object (its `object` node owns a class
	//     body) with a lambda on the right; without the keyword-only check this
	//     was chunked as a struct named "to".
	//   - `object {} to 1`, `object Foo bar {}`: the right operand is not a
	//     lambda body.
	//   - an anonymous object followed by `apply { }`.
	for _, src := range []string{
		"val p = 1 to 2\nx shl 3\n",
		"x to {}\n",
		"object {} to {}\n",
		"object {} to 1\n",
		"object Foo bar {}\n",
		"object : Runnable { override fun run() {} } apply {\n}\n",
	} {
		chunks, err := NewKotlinChunker().Chunk("s.kts", []byte(src))
		if err != nil {
			t.Fatalf("Chunk(%q) failed: %v", src, err)
		}
		if len(chunks) != 0 {
			t.Errorf("Chunk(%q) = %d chunks, want 0: %v", src, len(chunks), ktChunks(chunks))
		}
	}
}

func TestKotlinChunker_BareObjectWithACommentInItsHeader(t *testing.T) {
	// A comment is a named node, so `object /* c */ Name {}` gives the infix
	// expression four named children instead of three. Counting the comment
	// dropped the object from the index while the file reported as parsed.
	src := []byte("object /* registry */ Registry {\n    fun a() {}\n}\n\nobject Other /* c */ {\n}\n")
	chunks, err := NewKotlinChunker().Chunk("o.kt", src)
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	assertKotlinChunks(t, chunks, []ktChunk{
		{"Registry", semantic.ChunkStruct, 1, 3},
		{"a", semantic.ChunkMethod, 2, 2},
		{"Other", semantic.ChunkStruct, 5, 6},
	})
}

func TestKotlinChunker_DetachedAnnotationStaysWithItsDeclaration(t *testing.T) {
	// At file scope gotreesitter v0.13.4 splits `@Deprecated("x")` off the
	// declaration below it (an annotation node then a parenthesized
	// expression). The chunk must still start at the annotation, or its line
	// belongs to no chunk and the stored content loses what the class is marked
	// as. v0.58.0 keeps these annotations in the modifiers, so on it this source
	// no longer reaches the detached-annotation code; the two tests below do.
	src := []byte("@Suppress(\"a\")\n@Deprecated(\"b\")\nclass A {\n}\n\n@JvmName(\"c\")\nfun f() {}\n")
	chunks, err := NewKotlinChunker().Chunk("a.kt", src)
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	assertKotlinChunks(t, chunks, []ktChunk{
		{"A", semantic.ChunkStruct, 1, 4},
		{"f", semantic.ChunkFunction, 6, 7},
	})
	byName := chunksByName(chunks)
	if !strings.HasPrefix(byName["A"].Content, "@Suppress(\"a\")\n@Deprecated(\"b\")\nclass A") {
		t.Errorf("A content lost its annotations: %q", byName["A"].Content)
	}
	if byName["A"].Signature != "class A" {
		t.Errorf("A signature = %q, want %q", byName["A"].Signature, "class A")
	}
	if byName["f"].Signature != "fun f() {}" {
		t.Errorf("f signature = %q", byName["f"].Signature)
	}
}

func TestKotlinChunker_DetachedAnnotationBeforeABareObject(t *testing.T) {
	// A bare one-line object is parsed as an infix expression, and the
	// annotation above it comes back as a sibling of that expression, not part
	// of it: on v0.58.0 as a whole annotation, on v0.13.4 as an annotation then
	// a parenthesized expression. Either way the object's chunk must start at
	// the annotation, or line 1 belongs to no chunk.
	c := NewKotlinChunker()
	src := []byte("@Foo(\"x\")\nobject O { fun a() {} }\n")
	tree, err := ParseSource(src, c.lang)
	if err != nil {
		t.Fatal(err)
	}
	first := tree.RootNode().NamedChild(0)
	if got := first.Type(c.lang); got != "annotation" {
		t.Fatalf("precondition: the annotation must be detached from the object, first child is %s: %s", got, tree.RootNode().SExpr(c.lang))
	}
	tree.Release()

	chunks, err := c.Chunk("a.kt", src)
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	assertKotlinChunks(t, chunks, []ktChunk{
		{"O", semantic.ChunkStruct, 1, 2},
		{"a", semantic.ChunkMethod, 2, 2},
	})
	if o := chunksByName(chunks)["O"]; !strings.HasPrefix(o.Content, "@Foo(\"x\")\nobject O") {
		t.Errorf("O content lost its annotation: %q", o.Content)
	}
}

func TestKotlinChunker_SeveralDetachedAnnotationsBeforeABareObject(t *testing.T) {
	// Epic 49 F2. On v0.58.0 a second annotation before a bare one-line object
	// is the operator of a prefix expression whose operand is the object's
	// infix expression, and each further annotation nests one more prefix
	// expression. The walk had no case for it, so O and its method vanished
	// while the parse reported clean and nothing windowed the lines. On v0.13.4
	// these sources are an ERROR tree, which keeps a; the precondition below
	// skips there.
	c := NewKotlinChunker()
	for _, tc := range []struct {
		src  string
		line int // the object's line
	}{
		{"@Foo\n@Bar\nobject O { fun a() {} }\n", 3},
		{"@Foo\n@Bar\n@Baz\nobject O { fun a() {} }\n", 4},
		{"@Foo(\"x\")\n@Bar\nobject O { fun a() {} }\n", 3},
		{"@Foo\n@Bar(1, 2)\nobject O { fun a() {} }\n", 3},
		{"@Foo @Bar object O { fun a() {} }\n", 1},
	} {
		tree, err := ParseSource([]byte(tc.src), c.lang)
		if err != nil {
			t.Fatal(err)
		}
		root := tree.RootNode()
		sexpr := root.SExpr(c.lang)
		if root.Type(c.lang) == "ERROR" {
			tree.Release()
			t.Skipf("%q is an ERROR tree on this grammar, as on v0.13.4: %s", tc.src, sexpr)
		}
		if root.NamedChildCount() != 2 || root.NamedChild(1).Type(c.lang) != "prefix_expression" {
			tree.Release()
			t.Fatalf("precondition: %q must parse as an annotation then a prefix expression: %s", tc.src, sexpr)
		}
		tree.Release()

		chunks, err := c.Chunk("a.kt", []byte(tc.src))
		if err != nil {
			t.Fatalf("Chunk(%q) failed: %v", tc.src, err)
		}
		assertKotlinChunks(t, chunks, []ktChunk{
			{"O", semantic.ChunkStruct, 1, tc.line},
			{"a", semantic.ChunkMethod, tc.line, tc.line},
		})
		if o := chunksByName(chunks)["O"]; o.Content != strings.TrimSuffix(tc.src, "\n") {
			t.Errorf("O content = %q, want every annotation and the object", o.Content)
		}
	}

	// The prefix expression is unwrapped only to reach the object: an
	// annotated expression that is not one stays unchunked.
	for _, src := range []string{"@Foo\n@Bar\nx to y\n", "@Foo\n@Bar\nfoo()\n"} {
		chunks, err := c.Chunk("s.kts", []byte(src))
		if err != nil {
			t.Fatalf("Chunk(%q) failed: %v", src, err)
		}
		if len(chunks) != 0 {
			t.Errorf("Chunk(%q) = %v, want no chunks", src, ktChunks(chunks))
		}
	}
}

// ktUncovered lists the non-blank lines of src that no chunk holds.
func ktUncovered(src string, chunks []semantic.Chunk) []int {
	var out []int
	for i, line := range strings.Split(src, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		held := false
		for _, c := range chunks {
			if c.StartLine <= i+1 && i+1 <= c.EndLine {
				held = true
			}
		}
		if !held {
			out = append(out, i+1)
		}
	}
	return out
}

func TestKotlinChunker_AnnotatedDeclarationTheWalkCannotReadFallsBack(t *testing.T) {
	// Epic 49 F3. On v0.58.0 each source below parses with no ERROR node as an
	// annotation (or a label) before an expression that is really a
	// declaration: a modifier and `class` read as identifiers, or a bare
	// `object` keyword behind a label. The walk has no chunk to make of it, so
	// the class and its method vanished while the parse reported clean and
	// nothing windowed the lines. Chunk must report ErrParseTree, so the
	// fallback keeps what it can and windows every other line. v0.13.4 gives
	// these an ERROR tree, which the same assertions hold for, except the
	// label: v0.13.4 keeps it apart from the object, which then chunks.
	c := NewKotlinChunker()
	for _, src := range []string{
		"l@ object O { fun a() {} }\n",
		"@Foo\n@Bar\nprivate class C { fun a() {} }\n",
		"@Foo\n@Bar\nsealed class S { fun a() {} }\n",
		"@Foo\nprivate class C { fun a() {} }\n",
		// The same, inside the body of a bare object or class: the outer
		// chunk is kept, and the error still reaches Chunk.
		"object O {\n    @A\n    private class P { fun b() {} }\n}\n",
		"@Foo\n@Bar\nclass C {\n    @A\n    private class P { fun b() {} }\n}\n",
	} {
		tree, err := ParseSource([]byte(src), c.lang)
		if err != nil {
			t.Fatal(err)
		}
		first, sexpr := tree.RootNode().NamedChild(0).Type(c.lang), tree.RootNode().SExpr(c.lang)
		tree.Release()
		if first == "label" {
			t.Logf("skipping %q: the label is apart from the object on this grammar, as on v0.13.4: %s", src, sexpr)
			continue
		}
		if _, err := c.Chunk("a.kt", []byte(src)); !errors.Is(err, ErrParseTree) {
			t.Errorf("Chunk(%q) err = %v, want ErrParseTree", src, err)
		}
		chunks, reason, err := WithFallback(NewKotlinChunker()).ChunkWithFallback("a.kt", []byte(src))
		if err != nil {
			t.Fatalf("ChunkWithFallback(%q) failed: %v", src, err)
		}
		if reason != semantic.FallbackParseFailed {
			t.Errorf("ChunkWithFallback(%q) reason = %q, want %q", src, reason, semantic.FallbackParseFailed)
		}
		if lines := ktUncovered(src, chunks); len(lines) != 0 {
			t.Errorf("ChunkWithFallback(%q) left lines %v in no chunk: %v", src, lines, ktChunks(chunks))
		}
	}
}

func TestKotlinChunker_SeveralDetachedAnnotationsBeforeABareClass(t *testing.T) {
	// Epic 49 F3. On v0.58.0 `class C { ... }` or `interface I { ... }` after
	// two annotations is the bare-object shape with `class` or `interface` read
	// as an identifier in place of `object`. It returned no chunk and no error,
	// so C and its method were lost from a file reported as parsed. A comment
	// between the annotations ended the run, so the annotation above it was in
	// no chunk. v0.13.4 gives these an ERROR tree; the precondition skips there.
	c := NewKotlinChunker()
	for _, tc := range []struct {
		src  string
		want []ktChunk
	}{
		{"@Foo\n@Bar\nclass C { fun a() {} }\n", []ktChunk{
			{"C", semantic.ChunkStruct, 1, 3}, {"a", semantic.ChunkMethod, 3, 3},
		}},
		{"@Foo\n@Bar\ninterface I { fun a() }\n", []ktChunk{
			{"I", semantic.ChunkInterface, 1, 3}, {"a", semantic.ChunkMethod, 3, 3},
		}},
		{"@Foo\n// c\n@Bar\nobject O { fun a() {} }\n", []ktChunk{
			{"O", semantic.ChunkStruct, 1, 4}, {"a", semantic.ChunkMethod, 4, 4},
		}},
		{"@Foo\n/* c */\n@Bar\nclass C { fun a() {} }\n", []ktChunk{
			{"C", semantic.ChunkStruct, 1, 4}, {"a", semantic.ChunkMethod, 4, 4},
		}},
	} {
		tree, err := ParseSource([]byte(tc.src), c.lang)
		if err != nil {
			t.Fatal(err)
		}
		erroneous, sexpr := tree.RootNode().HasError(), tree.RootNode().SExpr(c.lang)
		tree.Release()
		if erroneous {
			t.Skipf("%q is an ERROR tree on this grammar, as on v0.13.4: %s", tc.src, sexpr)
		}

		chunks, err := c.Chunk("a.kt", []byte(tc.src))
		if err != nil {
			t.Fatalf("Chunk(%q) failed: %v", tc.src, err)
		}
		assertKotlinChunks(t, chunks, tc.want)
		if lines := ktUncovered(tc.src, chunks); len(lines) != 0 {
			t.Errorf("Chunk(%q) left lines %v in no chunk", tc.src, lines)
		}
		if top := chunksByName(chunks)[tc.want[0].Name]; top.Content != strings.TrimSuffix(tc.src, "\n") {
			t.Errorf("%s content = %q, want every annotation and the declaration", top.Name, top.Content)
		}
		if top := chunksByName(chunks)[tc.want[0].Name]; strings.HasPrefix(top.Signature, "@") {
			t.Errorf("%s signature = %q, want the declaration line", top.Name, top.Signature)
		}
	}
}

func TestKotlinChunker_AnnotatedExpressionsAreNotParseErrors(t *testing.T) {
	// Epic 49 F3. The guard for a declaration the walk cannot read must not
	// fire on ordinary annotated expressions, or a valid script is reported as
	// a parse failure and indexed as text windows. None of these hold a
	// keyword read as an identifier or a lone `object`: an anonymous object
	// has a body or a supertype, and a backquoted `class` is a real identifier.
	src := "fun f() {}\n\n@Foo\n@Bar\nx to y\n@Foo\n@Bar\nfoo()\n@Foo\nfoo()\n" +
		"@A\n@B\nrun { fun local() {} }\n@A @B object { }\n@A\n@B\n`class` C { }\n" +
		"@A\n@B\nthis.f()\n@A\n@B\nlistOf(1).forEach { println(it) }\n" +
		"@A\n@B\nobject : R { override fun run() {} }\n@A\nl@ run { return@l }\n"
	tree, err := ParseSource([]byte(src), NewKotlinChunker().lang)
	if err != nil {
		t.Fatal(err)
	}
	erroneous, sexpr := tree.RootNode().HasError(), tree.RootNode().SExpr(NewKotlinChunker().lang)
	tree.Release()
	if erroneous {
		t.Skipf("the script is an ERROR tree on this grammar, as on v0.13.4: %s", sexpr)
	}
	chunks, reason, err := WithFallback(NewKotlinChunker()).ChunkWithFallback("s.kts", []byte(src))
	if err != nil {
		t.Fatalf("ChunkWithFallback failed: %v", err)
	}
	if reason != semantic.FallbackNone {
		t.Errorf("reason = %q, want a clean parse", reason)
	}
	// The script's top-level statements are in no named chunk, so a clean
	// parse windows them (Epic 57 T2) rather than leaving them unindexed.
	assertKotlinChunks(t, chunks, []ktChunk{{"f", semantic.ChunkFunction, 1, 1}, {"s", semantic.ChunkFile, 2, 29}})
}

func TestKotlinChunker_AnnotationArgumentsDetachedFromTheAnnotation(t *testing.T) {
	// v0.13.4 parsed a file-scope `@Suppress("a")` as an annotation then a
	// parenthesized expression holding its arguments, and the walk keeps both
	// with the class below. v0.58.0 no longer produces that shape from any
	// source we know of, so the tree is built by hand to keep the guard tested
	// on it: without the guard the arguments end the annotation run and the
	// class starts at line 2.
	c := NewKotlinChunker()
	src := "@Suppress(\"a\")\nclass A {\n}\n"
	sym := func(name string) gotreesitter.Symbol {
		s, ok := c.lang.SymbolByName(name)
		if !ok {
			t.Fatalf("grammar has no %s symbol", name)
		}
		return s
	}
	point := func(at uint32) gotreesitter.Point {
		row := uint32(strings.Count(src[:at], "\n"))
		return gotreesitter.Point{Row: row, Column: at - uint32(strings.LastIndex(src[:at], "\n")+1)}
	}
	token := func(name string, named bool, from, to uint32) *gotreesitter.Node {
		return gotreesitter.NewLeafNode(sym(name), named, from, to, point(from), point(to))
	}
	parent := func(name string, kids ...*gotreesitter.Node) *gotreesitter.Node {
		return gotreesitter.NewParentNode(sym(name), true, kids, make([]gotreesitter.FieldID, len(kids)), 0)
	}
	annotation := parent("annotation", token("@", false, 0, 1), parent("user_type", token("type_identifier", true, 1, 9)))
	args := parent("parenthesized_expression", token("(", false, 9, 10), token("string_literal", true, 10, 13), token(")", false, 13, 14))
	class := parent("class_declaration", token("class", false, 15, 20), token("type_identifier", true, 21, 22),
		parent("class_body", token("{", false, 23, 24), token("}", false, 25, 26)))
	tree := gotreesitter.NewTree(parent("source_file", annotation, args, class), []byte(src), c.lang)
	defer tree.Release()

	var chunks []semantic.Chunk
	c.walk(tree.RootNode(), []byte(src), "a.kt", &chunks, "")
	assertKotlinChunks(t, chunks, []ktChunk{{"A", semantic.ChunkStruct, 1, 3}})
	if len(chunks) == 1 && chunks[0].Content != src[:26] {
		t.Errorf("A content = %q, want it to start at the annotation", chunks[0].Content)
	}
}

func TestKotlinChunker_DetachedAnnotationResetsTheStartColumn(t *testing.T) {
	// Defends ID regeneration when a declaration moves left to its detached
	// annotation: retaining the declaration's old column changes the ID.
	c := NewKotlinChunker()
	symbol := func(name string) gotreesitter.Symbol {
		s, ok := c.lang.SymbolByName(name)
		if !ok {
			t.Fatalf("grammar has no %s symbol", name)
		}
		return s
	}
	src := []byte("@Foo class A {}")
	outer := gotreesitter.NewLeafNode(symbol("annotation"), true, 0, 4, gotreesitter.Point{}, gotreesitter.Point{Column: 4})
	node := gotreesitter.NewLeafNode(symbol("class_declaration"), true, 5, 15, gotreesitter.Point{Column: 5}, gotreesitter.Point{Column: 15})
	chunk := c.chunk(node, outer, src, "a.kt", semantic.ChunkStruct, "A")
	if chunk.StartLine != 1 || chunk.StartCol != 0 || chunk.ID != chunk.GenerateID() {
		t.Errorf("chunk = %+v, regenerated ID = %q; want line 1, column 0 and a matching ID", chunk, chunk.GenerateID())
	}
}

func TestKotlinChunker_AnnotationIsNotTheSignature(t *testing.T) {
	// An annotation inside the modifiers starts the declaration's first line.
	// The signature is what results display; "@JvmStatic" alone would hide the
	// function, and "@Deprecated(...)" would hide the class.
	chunks, err := NewKotlinChunker().Chunk("sample.kt", readTestFile(t, "kotlin", "sample.kt"))
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	sigs := map[string]string{}
	for _, c := range chunks {
		sigs[c.Name+"/"+strconv.Itoa(c.StartLine)] = c.Signature
	}
	want := map[string]string{
		"zero/53":      "fun zero(): Expr = Zero",
		"Circle/9":     "class Circle(private val r: Double) : Shape",
		"Circle/11":    "constructor() : this(1.0)",
		"area/13":      "override fun area(): Double",
		"Companion/52": "companion object",
		"shout/48":     "fun String.shout(): String = uppercase()",
	}
	for k, w := range want {
		if sigs[k] != w {
			t.Errorf("signature %s = %q, want %q", k, sigs[k], w)
		}
	}
	for _, c := range chunks {
		if c.Name == "zero" && !strings.HasPrefix(c.Content, "@JvmStatic") {
			t.Errorf("zero content lost its annotation: %q", c.Content)
		}
	}
}

func TestKotlinChunker_LocalDeclarationsAreNotChunked(t *testing.T) {
	// A function body is not a scope the index chunks: a local fun or an
	// anonymous object inside main is part of main's chunk, not its own.
	src := []byte("fun main() {\n    val o = object : Runnable {\n        override fun run() {}\n    }\n    fun local() {}\n}\n")
	chunks, err := NewKotlinChunker().Chunk("m.kt", src)
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	assertKotlinChunks(t, chunks, []ktChunk{{"main", semantic.ChunkFunction, 1, 6}})
}

func TestKotlinChunker_ChunkFields(t *testing.T) {
	// Every chunk must be storable: ID, language tag, path, valid line range.
	chunks, err := NewKotlinChunker().Chunk("sample.kt", readTestFile(t, "kotlin", "sample.kt"))
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}
	ids := map[string]bool{}
	for _, c := range chunks {
		if c.ID == "" || c.Language != "kotlin" || c.FilePath != "sample.kt" ||
			c.StartLine <= 0 || c.EndLine < c.StartLine || c.Content == "" || c.Signature == "" {
			t.Errorf("bad chunk: %+v", c)
		}
		if ids[c.ID] {
			t.Errorf("duplicate chunk ID %s for %q", c.ID, c.Name)
		}
		ids[c.ID] = true
	}
}

func TestKotlinChunker_EmptySourceYieldsNoChunks(t *testing.T) {
	// Empty or declaration-free files are normal input: no error, no chunks.
	for _, src := range []string{"", "package a\n", "val x = 1\n"} {
		chunks, err := NewKotlinChunker().Chunk("E.kt", []byte(src))
		if err != nil || len(chunks) != 0 {
			t.Errorf("Chunk(%q) = %d chunks, err %v; want 0, nil", src, len(chunks), err)
		}
	}
}

func TestKotlinChunker_SyntaxErrorIsReported(t *testing.T) {
	// A broken file must return ErrParseTree so the fallback wrapper can window
	// it instead of the walk silently passing a partial file off as whole.
	_, err := NewKotlinChunker().Chunk("B.kt", []byte("class A { fun f( { \n"))
	if err == nil {
		t.Error("expected ErrParseTree for broken source")
	}
}

func TestKotlinChunker_NamelessDeclarationIsDropped(t *testing.T) {
	// The name guard: a node without an identifier must not become a chunk.
	c := NewKotlinChunker()
	src := []byte("package a\n")
	tree, err := ParseSource(src, c.lang)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Release()
	var out []semantic.Chunk
	c.extractType(tree.RootNode(), tree.RootNode(), src, "a.kt", &out)
	c.extractFunction(tree.RootNode(), tree.RootNode(), src, "a.kt", &out, false)
	if len(out) != 0 {
		t.Errorf("emitted chunks for nameless nodes: %+v", out)
	}
}
