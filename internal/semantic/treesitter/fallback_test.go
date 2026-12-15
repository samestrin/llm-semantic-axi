package treesitter

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// brokenPython does not parse: the def has no colon and the call is unclosed.
// The class after it is valid.
const brokenPython = "def broken(x\n    return x +\n\nclass Fine:\n    pass\n"

// unparseablePython is brokenPython with the class broken too, so no
// declaration in it parses and the whole file must become text windows.
const unparseablePython = "def broken(x\n    return x +\n\nclass Fine(:\n    pass\n"

const cleanPython = "def ok(x):\n    return x\n"

// stubChunker returns whatever it was told to, so a test can drive the
// wrapper down each path without needing source a grammar rejects.
type stubChunker struct {
	chunks []semantic.Chunk
	err    error
	panics bool
}

func (s *stubChunker) Chunk(string, []byte) ([]semantic.Chunk, error) {
	if s.panics {
		panic("grammar blew up")
	}
	return s.chunks, s.err
}
func (s *stubChunker) SupportedExtensions() []string { return []string{"stub"} }

func assertTextWindows(t *testing.T, chunks []semantic.Chunk, path string) {
	t.Helper()
	if len(chunks) == 0 {
		t.Fatal("fallback produced no chunks; the file would drop silently")
	}
	for _, c := range chunks {
		if c.Type != semantic.ChunkFile {
			t.Errorf("chunk %q has type %q, want the generic chunker's %q", c.Name, c.Type, semantic.ChunkFile)
		}
		if c.StartCol != 0 || c.ID != c.GenerateID() {
			t.Errorf("window %q has column %d and ID %q (regenerated %q)", c.Name, c.StartCol, c.ID, c.GenerateID())
		}
		if c.FilePath != path {
			t.Errorf("chunk path = %q, want %q", c.FilePath, path)
		}
	}
	if chunks[0].StartLine != 1 {
		t.Errorf("first text window starts at line %d, want 1", chunks[0].StartLine)
	}
}

// partlyBrokenPython has one broken line (6) between three valid statements.
// gotreesitter v0.13.4's error swallowed `after` too, so the walk returned `ok`
// alone; v0.58.0 confines the error to line 6 and returns `ok` and `after`.
// Lines 1 and 6 would drop without the gap windows.
const partlyBrokenPython = "import os\n\ndef ok(x):\n    return x\n\nwhile True print(\n\ndef after(y):\n    return y\n"

// Defends AC2 at its source: a tree with an error node used to yield whatever
// nodes the walk happened to find, so a broken file indexed as a partial (or
// empty) set of chunks and nothing said so.
func TestTreeError_ReportsATreeWithAnErrorNode(t *testing.T) {
	lang := NewPythonChunker().lang
	tree, err := ParseSource([]byte(brokenPython), lang)
	if err != nil {
		t.Fatalf("ParseSource(broken): %v", err)
	}
	if err := TreeError(tree); !errors.Is(err, ErrParseTree) {
		t.Errorf("TreeError(broken) = %v, want ErrParseTree", err)
	}
	tree.Release()

	tree, err = ParseSource([]byte(cleanPython), lang)
	if err != nil {
		t.Fatalf("ParseSource(clean): %v", err)
	}
	if err := TreeError(tree); err != nil {
		t.Errorf("TreeError(clean) = %v, want nil", err)
	}
	tree.Release()
}

// brokenSamples holds, per extension, source whose first definition parses
// and whose tail does not.
var brokenSamples = map[string]string{
	"py": "def ok(x):\n    return x\n\nwhile True print(\n", "pyw": "def ok(x):\n    return x\n\nwhile True print(\n", "pyi": "def ok(x):\n    return x\n\nwhile True print(\n",
	"js": "function ok() { return 1 }\nfunction (\n", "jsx": "function ok() { return 1 }\nfunction (\n", "mjs": "function ok() { return 1 }\nfunction (\n", "cjs": "function ok() { return 1 }\nfunction (\n",
	"ts": "function ok() { return 1 }\nfunction (\n", "tsx": "function ok() { return 1 }\nfunction (\n", "mts": "function ok() { return 1 }\nfunction (\n", "cts": "function ok() { return 1 }\nfunction (\n",
	"php": "<?php\nfunction ok() { return 1; }\nfunction broken( {\n", "phtml": "<?php\nfunction ok() { return 1; }\nfunction broken( {\n", "php5": "<?php\nfunction ok() { return 1; }\nfunction broken( {\n", "php7": "<?php\nfunction ok() { return 1; }\nfunction broken( {\n",
	"rs":   "fn ok() {}\nfn broken( {\n",
	"c":    "int ok(void) { return 1; }\nint broken( {\n",
	"java": "class ok {}\nclass Broken { void f( {\n",
	"rb":   "def ok\n  1\nend\n\ndef broken(\n",
	"cpp":  "int ok() { return 1; }\nint broken( {\n", "cxx": "int ok() { return 1; }\nint broken( {\n", "cc": "int ok() { return 1; }\nint broken( {\n", "hpp": "int ok() { return 1; }\nint broken( {\n", "hxx": "int ok() { return 1; }\nint broken( {\n", "hh": "int ok() { return 1; }\nint broken( {\n", "h": "int ok() { return 1; }\nint broken( {\n",
	"cs": "class ok {}\nclass Broken { void f( {\n",
	"kt": "fun ok() = 1\nclass Broken { fun f( {\n", "kts": "fun ok() = 1\nclass Broken { fun f( {\n",
}

// Defends the contract every chunker owes the wrapper: return the chunks the
// walk found together with ErrParseTree. A chunker that returns nil error on a
// broken tree is never counted; one that returns no chunks loses the named
// definitions the board chose to keep (EST-3580, hybrid). A new chunker that
// registers an extension without a sample here fails this test on purpose.
func TestChunkers_ReturnTheirChunksWithErrParseTree(t *testing.T) {
	factory := semantic.NewChunkerFactory()
	RegisterAll(factory)
	for _, ext := range factory.SupportedExtensions() {
		src, ok := brokenSamples[ext]
		if !ok {
			t.Errorf("no broken sample for %q: add one so its chunker is proven to report parse errors", ext)
			continue
		}
		c, _ := factory.GetChunker(ext)
		chunks, err := unwrap(c).Chunk("a."+ext, []byte(src))
		if !errors.Is(err, ErrParseTree) {
			t.Errorf("%s: err = %v, want ErrParseTree", ext, err)
		}
		if len(chunks) == 0 || chunks[0].Name != "ok" {
			t.Errorf("%s: chunks = %+v, want the parsed `ok` kept", ext, chunks)
		}
	}
}

// Defends Epic 49 ledger row 4: gotreesitter v0.58.0 puts the parsed `ok` of
// a broken PHP or Java file inside an ERROR child of the root, where v0.13.4
// put it directly under an ERROR root. The walks skipped ERROR children, so
// the named `ok` became part of an anonymous text window. Through the
// fallback, the file must keep `ok` exactly as v0.13.4 chunked it and window
// every other nonblank line.
func TestFallback_PHPAndJavaKeepTheNamedChunkBelowAnErrorNode(t *testing.T) {
	cases := []struct {
		ext, content string
		kind         semantic.ChunkType
		line         int
	}{
		{"php", "function ok() { return 1; }", semantic.ChunkFunction, 2},
		{"phtml", "function ok() { return 1; }", semantic.ChunkFunction, 2},
		{"php5", "function ok() { return 1; }", semantic.ChunkFunction, 2},
		{"php7", "function ok() { return 1; }", semantic.ChunkFunction, 2},
		{"java", "class ok {}", semantic.ChunkStruct, 1},
	}
	factory := semantic.NewChunkerFactory()
	RegisterAll(factory)
	for _, tc := range cases {
		t.Run(tc.ext, func(t *testing.T) {
			c, _ := factory.GetChunker(tc.ext)
			src := brokenSamples[tc.ext]
			chunks, reason, err := c.(*Fallback).ChunkWithFallback("a."+tc.ext, []byte(src))
			if err != nil || reason != semantic.FallbackParseFailed {
				t.Fatalf("ChunkWithFallback: reason=%q err=%v, want parse_failed", reason, err)
			}
			var ok []semantic.Chunk
			for _, ch := range chunks {
				if ch.Type != semantic.ChunkFile {
					ok = append(ok, ch)
				}
			}
			if len(ok) != 1 || ok[0].Name != "ok" || ok[0].Type != tc.kind ||
				ok[0].StartLine != tc.line || ok[0].EndLine != tc.line || ok[0].Content != tc.content {
				t.Fatalf("named chunks = %+v, want `ok` (%s) at line %d holding %q", ok, tc.kind, tc.line, tc.content)
			}
			covered := map[int]bool{}
			for _, ch := range chunks {
				for l := ch.StartLine; l <= ch.EndLine; l++ {
					covered[l] = true
				}
			}
			// A PHP open tag alone holds no code and gets no window (Epic 60 T1).
			for i, line := range strings.Split(src, "\n") {
				if strings.TrimSpace(line) != "" && line != "<?php" && !covered[i+1] {
					t.Errorf("line %d %q is in no chunk", i+1, line)
				}
			}
		})
	}
}

// Defends the blank-gap skip: the blank lines between two parsed functions
// are not dropped code, and a whitespace-only window would be an empty search
// hit embedded for nothing.
func TestFallback_BlankGapsBetweenNamedChunksGetNoWindow(t *testing.T) {
	src := "def a():\n    return 1\n    \n\t\ndef b():\n    return 2\n\nwhile True print(\n"
	chunks, reason, err := WithFallback(NewPythonChunker()).ChunkWithFallback("g.py", []byte(src))
	if err != nil || reason == semantic.FallbackNone {
		t.Fatalf("ChunkWithFallback: reason=%q err=%v", reason, err)
	}
	for _, c := range chunks {
		if c.Type == semantic.ChunkFile && strings.TrimSpace(c.Content) == "" {
			t.Errorf("window %d-%d holds only whitespace", c.StartLine, c.EndLine)
		}
	}
	if len(chunks) != 3 {
		t.Errorf("got %d chunks, want a, b and one window for the broken tail: %+v", len(chunks), chunks)
	}
}

// Defends the board's choice (EST-3580, hybrid): a partly parsed file keeps
// its named chunks, and only the lines no chunk covers become text windows.
// Replacing the whole file threw away 610 named chunks from 36 valid CPython
// stdlib files that gotreesitter flags; keeping only the named chunks would
// drop `import os` and the broken line 6 here without a word. Epic 49 ledger
// row 1 (better): v0.13.4 put the valid `def after` in a window because its
// error swallowed it; v0.58.0 names it, so it is expected as a named chunk.
func TestFallback_PartlyParsedFileKeepsNamedChunksAndWindowsTheRest(t *testing.T) {
	chunks, reason, err := WithFallback(NewPythonChunker()).ChunkWithFallback("p.py", []byte(partlyBrokenPython))
	if err != nil {
		t.Fatalf("ChunkWithFallback: %v", err)
	}
	if reason == semantic.FallbackNone {
		t.Error("a partly parsed file was not reported as a fallback")
	}

	var named, windows []semantic.Chunk
	for _, c := range chunks {
		if c.Type == semantic.ChunkFile {
			windows = append(windows, c)
		} else {
			named = append(named, c)
		}
	}
	if len(named) != 2 ||
		named[0].Name != "ok" || named[0].Type != semantic.ChunkFunction || named[0].StartLine != 3 || named[0].EndLine != 4 ||
		named[1].Name != "after" || named[1].Type != semantic.ChunkFunction || named[1].StartLine != 8 || named[1].EndLine != 9 ||
		!strings.HasPrefix(named[1].Content, "def after(y):") {
		t.Fatalf("named chunks = %+v, want function `ok` at lines 3-4 and function `after` at lines 8-9", named)
	}

	var text strings.Builder
	for _, w := range windows {
		for _, n := range named {
			if w.StartLine <= n.EndLine && w.EndLine >= n.StartLine {
				t.Errorf("window %d-%d overlaps the named chunk %s at %d-%d", w.StartLine, w.EndLine, n.Name, n.StartLine, n.EndLine)
			}
		}
		if strings.TrimSpace(w.Content) == "" {
			t.Errorf("window %d-%d holds only whitespace", w.StartLine, w.EndLine)
		}
		text.WriteString(w.Content)
	}
	for _, want := range []string{"import os", "while True print("} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("no text window holds %q; that line dropped", want)
		}
	}
	for _, w := range windows {
		if strings.Contains(w.Content, "while True print(") && (w.StartLine > 6 || w.EndLine < 6) {
			t.Errorf("window holding the broken line spans %d-%d, which does not include its line 6", w.StartLine, w.EndLine)
		}
	}
	for i := 1; i < len(chunks); i++ {
		if chunks[i].StartLine < chunks[i-1].StartLine {
			t.Errorf("chunks are not in line order: %d after %d", chunks[i].StartLine, chunks[i-1].StartLine)
		}
	}
}

// Defends the fallback itself: an unparseable file must come back as text
// windows from the generic chunker and be flagged, never as nothing.
func TestFallback_UnparseableFileBecomesTextWindows(t *testing.T) {
	w := WithFallback(NewPythonChunker())

	chunks, reason, err := w.ChunkWithFallback("pkg/unparseable.py", []byte(unparseablePython))
	if err != nil {
		t.Fatalf("ChunkWithFallback: %v", err)
	}
	if reason == semantic.FallbackNone {
		t.Error("an unparseable file was not reported as a fallback")
	}
	assertTextWindows(t, chunks, "pkg/unparseable.py")

	// Epic 49 ledger row 2 (better): in brokenPython only lines 1-2 are broken.
	// gotreesitter v0.13.4 recovered nothing, so the valid `class Fine` was a
	// text window too; v0.58.0 names it and windows only the broken lines.
	chunks, reason, err = w.ChunkWithFallback("pkg/broken.py", []byte(brokenPython))
	if err != nil {
		t.Fatalf("ChunkWithFallback: %v", err)
	}
	if reason == semantic.FallbackNone {
		t.Error("a file that does not parse was not reported as a fallback")
	}
	assertBrokenPythonKeepsFine(t, chunks, "pkg/broken.py")
}

// assertBrokenPythonKeepsFine checks brokenPython's chunks: the broken lines
// 1-2 in one text window starting at line 1, and the valid class as the named
// struct `Fine` at lines 4-5.
func assertBrokenPythonKeepsFine(t *testing.T, chunks []semantic.Chunk, path string) {
	t.Helper()
	if len(chunks) != 2 {
		t.Fatalf("chunks = %+v, want a window for lines 1-2 and the class `Fine`", chunks)
	}
	for _, c := range chunks {
		if c.FilePath != path {
			t.Errorf("chunk path = %q, want %q", c.FilePath, path)
		}
	}
	window, fine := chunks[0], chunks[1]
	if window.Type != semantic.ChunkFile || window.StartLine != 1 || window.EndLine < 2 || window.EndLine > 3 ||
		!strings.Contains(window.Content, "def broken(x") || !strings.Contains(window.Content, "return x +") {
		t.Errorf("first chunk = %+v, want a text window from line 1 holding the broken lines 1-2", window)
	}
	if fine.Type != semantic.ChunkStruct || fine.Name != "Fine" || fine.StartLine != 4 || fine.EndLine != 5 ||
		fine.Content != "class Fine:\n    pass" {
		t.Errorf("second chunk = %+v, want the struct `Fine` at lines 4-5", fine)
	}
}

// Defends the clean path: a file that parses keeps its functions and classes
// and is not counted, or the count would mean nothing.
func TestFallback_CleanFileKeepsTreeSitterChunks(t *testing.T) {
	w := WithFallback(NewPythonChunker())

	chunks, reason, err := w.ChunkWithFallback("ok.py", []byte(cleanPython))
	if err != nil {
		t.Fatalf("ChunkWithFallback: %v", err)
	}
	if reason != semantic.FallbackNone {
		t.Error("a clean file was reported as a fallback")
	}
	if len(chunks) != 1 || chunks[0].Name != "ok" || chunks[0].Type != semantic.ChunkFunction {
		t.Errorf("chunks = %+v, want the one function `ok`", chunks)
	}
}

// Defends the plain Chunker path: callers that do not ask about fallback
// (anything holding a semantic.Chunker) still get text windows, not an error.
func TestFallback_ChunkAlsoFallsBack(t *testing.T) {
	w := WithFallback(NewPythonChunker())

	chunks, err := w.Chunk("unparseable.py", []byte(unparseablePython))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	assertTextWindows(t, chunks, "unparseable.py")

	// Epic 49 ledger row 3 (better): the same parser change as row 2 through
	// Chunk. A file that only partly parses still returns chunks and no error,
	// and on v0.58.0 those include the valid class `Fine`.
	chunks, err = w.Chunk("broken.py", []byte(brokenPython))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	assertBrokenPythonKeepsFine(t, chunks, "broken.py")
}

// Defends "a file never drops silently" against the two other ways a chunker
// can fail: returning an error, and panicking on input its grammar mishandles.
// Before the wrapper, the first skipped the file and the second killed the run.
func TestFallback_ChunkerErrorAndPanicFallBack(t *testing.T) {
	cases := map[string]*stubChunker{
		"error": {err: errors.New("parser gave up")},
		"panic": {panics: true},
	}
	for name, inner := range cases {
		t.Run(name, func(t *testing.T) {
			chunks, reason, err := WithFallback(inner).ChunkWithFallback("a.stub", []byte("line one\nline two\n"))
			if err != nil {
				t.Fatalf("ChunkWithFallback: %v", err)
			}
			if reason == semantic.FallbackNone {
				t.Error("the failure was not reported as a fallback")
			}
			assertTextWindows(t, chunks, "a.stub")
		})
	}
}

// Defends the line between the two fallbacks: only ErrParseTree vouches for
// the chunks returned with it. A chunker that fails any other way may hand
// back half-built chunks, and keeping them would mix them with windows over
// the rest of the file. The whole file must be windowed instead.
func TestFallback_NonParseErrorDiscardsPartialChunks(t *testing.T) {
	half := semantic.Chunk{FilePath: "a.stub", Type: semantic.ChunkFunction, Name: "half", StartLine: 1, EndLine: 1}
	inner := &stubChunker{chunks: []semantic.Chunk{half}, err: errors.New("parser gave up")}

	chunks, reason, err := WithFallback(inner).ChunkWithFallback("a.stub", []byte("line one\nline two\nline three"))
	if err != nil {
		t.Fatalf("ChunkWithFallback: %v", err)
	}
	if reason == semantic.FallbackNone {
		t.Error("the failure was not reported as a fallback")
	}
	assertTextWindows(t, chunks, "a.stub") // fails on the kept `half` chunk
	if last := chunks[len(chunks)-1]; last.EndLine != 3 {
		t.Errorf("windows end at line %d, want 3: the whole file", last.EndLine)
	}
}

// Defends the wrapper's transparency: it must claim exactly the inner
// chunker's extensions, or the registry would route files to the wrong place.
func TestFallback_ForwardsExtensionsAndUnwraps(t *testing.T) {
	inner := NewRustChunker()
	w := WithFallback(inner)

	got, want := w.SupportedExtensions(), inner.SupportedExtensions()
	if len(got) != len(want) || got[0] != want[0] {
		t.Errorf("SupportedExtensions = %v, want %v", got, want)
	}
	if w.Unwrap() != inner {
		t.Errorf("Unwrap = %T, want the inner chunker", w.Unwrap())
	}
}

// Defends "a wrapper the registry applies to every tree-sitter chunker": a
// chunker registered without it would drop broken files with no count, and
// T3-T6 add chunkers that must get the fallback without opting in.
func TestRegistry_WrapsEveryChunkerInTheFallback(t *testing.T) {
	r := NewRegistry()
	r.Add(func() semantic.Chunker { return &fakeChunker{exts: []string{"fake"}} })
	factory := semantic.NewChunkerFactory()
	r.RegisterInto(factory)

	c, ok := factory.GetChunker("fake")
	if !ok {
		t.Fatal("fake chunker not registered")
	}
	if _, ok := c.(semantic.FallbackChunker); !ok {
		t.Errorf("registered chunker is %T, not wrapped in the fallback", c)
	}

	factory = semantic.NewChunkerFactory()
	RegisterAll(factory)
	for _, ext := range factory.SupportedExtensions() {
		c, _ := factory.GetChunker(ext)
		if _, ok := c.(semantic.FallbackChunker); !ok {
			t.Errorf("extension %q registered to %T without the fallback", ext, c)
		}
	}
}

// refStub is a stubChunker that also extracts refs, or panics doing so.
type refStub struct {
	stubChunker
	refs   []semantic.ChunkRef
	panics bool
}

func (s *refStub) ExtractRefs(string, []byte, []semantic.Chunk) ([]semantic.ChunkRef, error) {
	if s.panics {
		panic("ref walk blew up")
	}
	return s.refs, nil
}

// Defends the edges of every tree-sitter language: the registry wraps each
// chunker in the fallback, and the index only asks the chunker it was given
// whether it extracts refs. A wrapper that hid RefExtractor stored zero edges
// for every language behind it, and callers and refs answered empty.
func TestFallback_ForwardsRefExtraction(t *testing.T) {
	want := []semantic.ChunkRef{{ChunkID: "a", RefType: semantic.RefCalls, RefName: "b"}}
	got, err := WithFallback(&refStub{refs: want}).ExtractRefs("x.stub", nil, nil)
	if err != nil || len(got) != 1 || got[0] != want[0] {
		t.Errorf("ExtractRefs = %+v, %v; want the inner chunker's %+v", got, err, want)
	}

	got, err = WithFallback(&stubChunker{}).ExtractRefs("x.stub", nil, nil)
	if err != nil || len(got) != 0 {
		t.Errorf("chunker without refs: ExtractRefs = %+v, %v; want none and no error", got, err)
	}
}

// Defends the index run: the fallback exists so one malformed file cannot end
// it, and a panic in the ref walk would end it just the same.
func TestFallback_RefExtractionPanicIsAnError(t *testing.T) {
	_, err := WithFallback(&refStub{panics: true}).ExtractRefs("x.stub", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "ref walk blew up") {
		t.Errorf("ExtractRefs err = %v, want the panic as an error", err)
	}
}

// Defends the reason a file was windowed reaching the caller: a parse-tree
// error is the file's fault, a parse-budget exhaustion is a limit rather than
// bad syntax, and a chunker error or panic is not the file's fault. The budget
// error also wraps ErrParseTree, so classifying the tree error first would
// misreport it as parse_failed.
func TestFallback_ReportsWhyItFellBack(t *testing.T) {
	cases := map[string]struct {
		stub *stubChunker
		want semantic.FallbackReason
	}{
		"clean":        {&stubChunker{chunks: []semantic.Chunk{{Name: "ok", Type: semantic.ChunkFunction}}}, semantic.FallbackNone},
		"parse error":  {&stubChunker{err: ErrParseTree}, semantic.FallbackParseFailed},
		"parse budget": {&stubChunker{err: fmt.Errorf("%w: %w", ErrParseBudget, ErrParseTree)}, semantic.FallbackParseBudget},
		"error":        {&stubChunker{err: errors.New("grammar blew up")}, semantic.FallbackChunkerFailed},
		"panic":        {&stubChunker{panics: true}, semantic.FallbackChunkerFailed},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			chunks, reason, err := WithFallback(c.stub).ChunkWithFallback("x.stub", []byte("body\n"))
			if err != nil {
				t.Fatalf("ChunkWithFallback: %v", err)
			}
			if reason != c.want {
				t.Errorf("reason = %q, want %q", reason, c.want)
			}
			if c.want == semantic.FallbackParseBudget {
				assertTextWindows(t, chunks, "x.stub")
			}
		})
	}
}

// Defends the index against one chunk returned twice (Epic 49 T3). For
// "namespace N { class A { void F() { Bad(1) +; } } }" gotreesitter v0.58.0
// nests a second namespace_declaration with the same span inside the first,
// so the C# walk emits `N` twice with one ID, and the chunks table's primary
// key then fails the whole index run. v0.13.4 never returns from that source,
// so a stub stands in for it. Only exact copies go: two chunks that share an
// ID but differ are left for the caller to see.
func TestFallback_DropsAChunkReturnedTwice(t *testing.T) {
	n := semantic.Chunk{ID: "n", Name: "N", Type: semantic.ChunkFile, StartLine: 1, EndLine: 1, Content: "namespace N { }"}
	a := semantic.Chunk{ID: "a", Name: "A", Type: semantic.ChunkStruct, StartLine: 1, EndLine: 1, Content: "class A { }"}
	for name, err := range map[string]error{"clean": nil, "parse error": ErrParseTree} {
		t.Run(name, func(t *testing.T) {
			stub := &stubChunker{chunks: []semantic.Chunk{n, n, a}, err: err}
			chunks, _, cerr := WithFallback(stub).ChunkWithFallback("x.stub", []byte("namespace N { }\n"))
			if cerr != nil {
				t.Fatalf("ChunkWithFallback: %v", cerr)
			}
			var got []string
			for _, c := range chunks {
				got = append(got, c.Name+":"+c.Content)
			}
			want := []string{"N:namespace N { }", "A:class A { }"}
			if strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("chunks = %q, want %q", got, want)
			}
		})
	}
}

// Defends the fallback window size matching the generic chunker the index uses
// for text files: one number, so a fallen-back file is windowed like any other
// text file instead of by a copy that can drift.
func TestFallback_WindowSizeIsTheGenericChunkerSize(t *testing.T) {
	if fallbackMaxChunkSize != semantic.GenericMaxChunkSize {
		t.Errorf("fallbackMaxChunkSize = %d, want semantic.GenericMaxChunkSize (%d)",
			fallbackMaxChunkSize, semantic.GenericMaxChunkSize)
	}
}

// cleanCpp parses cleanly, and its `#include` and `using` lines sit outside
// the one named chunk, `main`: the shape of nlohmann/json's array.cpp that
// row 4c2b4a55134878c4 reports.
const cleanCpp = "#include <iostream>\n#include <nlohmann/json.hpp>\n\nusing nlohmann::json;\n\nint main()\n{\n    json j = {1, 2};\n    std::cout << j << '\\n';\n}\n"

// cleanGo has a package clause and imports outside its one function. Go is
// chunked by GoChunker, which the fallback does not wrap and which windows
// those lines itself (Epic 59 T2).
const cleanGo = "package demo\n\nimport (\n\t\"fmt\"\n)\n\nfunc Hello() {\n\tfmt.Println(\"hi\")\n}\n"

// Defends Epic 57 T2: on a clean parse, top-level lines outside every named
// chunk (C++ `#include` and `using`) were in no chunk at all, so the index
// never saw them and a search for them found nothing, with nothing saying
// why. They must be stored as text windows, without the file being reported
// as a fallback (it parsed), without moving the named chunk's ID, and
// without changing what the unwrapped Go chunker yields.
func TestFallback_CleanParseIndexesLinesOutsideNamedChunks(t *testing.T) {
	storage, err := semantic.NewSQLiteStorage(filepath.Join(t.TempDir(), "semantic.db"), 4)
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	t.Cleanup(func() {
		if err := storage.Close(); err != nil {
			t.Error(err)
		}
	})
	// The factory the CLI builds: GoChunker bare, tree-sitter chunkers wrapped.
	factory := semantic.NewChunkerFactory()
	MustRegister(factory, semantic.NewGoChunker())
	RegisterAll(factory)
	if c, _ := factory.GetChunker("cpp"); c == nil {
		t.Fatal("no chunker registered for .cpp")
	} else if _, wrapped := c.(*Fallback); !wrapped {
		t.Fatalf("registered .cpp chunker is %T, want the *Fallback the index uses", c)
	}
	if c, _ := factory.GetChunker("go"); c == nil {
		t.Fatal("no chunker registered for .go")
	} else if _, wrapped := c.(*Fallback); wrapped {
		t.Fatal("the .go chunker is wrapped in the fallback; this test assumes GoChunker is not")
	}

	dir := t.TempDir()
	cppPath, goPath := filepath.Join(dir, "array.cpp"), filepath.Join(dir, "demo.go")
	writePython(t, dir, "array.cpp", cleanCpp)
	writePython(t, dir, "demo.go", cleanGo)
	ctx := context.Background()
	result, err := semantic.NewIndexManager(storage, fakeEmbedder{}, factory).Index(ctx, dir, semantic.IndexOptions{})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if len(result.FallbackFiles) != 0 || result.FilesFallback != 0 {
		t.Errorf("Index reported fallback files %v (%d); a clean parse is not a fallback", result.FallbackFiles, result.FilesFallback)
	}
	if fallbacks, err := storage.ListFallbackFiles(ctx); err != nil || len(fallbacks) != 0 {
		t.Errorf("ListFallbackFiles = %v, %v; want none: both files parsed", fallbacks, err)
	}

	stored := map[string][]semantic.Chunk{}
	all, err := storage.List(ctx, semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, c := range all {
		stored[c.FilePath] = append(stored[c.FilePath], c)
	}

	// Every non-blank line of the C++ file is in a stored chunk, and the
	// include and using lines are held by one whose text has them.
	lines := strings.Split(cleanCpp, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		held := false
		for _, c := range stored[cppPath] {
			if c.StartLine <= i+1 && i+1 <= c.EndLine && strings.Contains(c.Content, line) {
				held = true
			}
		}
		if !held {
			t.Errorf("line %d %q is in no stored chunk of %s: %+v", i+1, line, cppPath, stored[cppPath])
		}
	}

	// The named chunk keeps the ID the bare chunker gives it.
	bare, err := NewCppChunker().Chunk(cppPath, []byte(cleanCpp))
	if err != nil {
		t.Fatalf("bare CppChunker: %v", err)
	}
	ids := map[string]bool{}
	for _, c := range stored[cppPath] {
		ids[c.ID] = true
	}
	for _, b := range bare {
		if !ids[b.ID] {
			t.Errorf("named chunk %s (%s) is not stored under its old ID", b.Name, b.ID)
		}
	}

	// GoChunker is not wrapped, so the Go file yields what it does unwrapped:
	// since Epic 59 T2 that includes its own window over the package clause
	// and imports. Storage lists chunks in its own order, so match them by ID.
	goBare, err := semantic.NewGoChunker().Chunk(goPath, []byte(cleanGo))
	if err != nil {
		t.Fatalf("GoChunker: %v", err)
	}
	if got := stored[goPath]; len(got) != len(goBare) {
		t.Errorf("Go file stored %d chunks, want the %d GoChunker gives: %+v", len(got), len(goBare), got)
	} else {
		byID := map[string]semantic.Chunk{}
		for _, c := range got {
			byID[c.ID] = c
		}
		for _, want := range goBare {
			c, ok := byID[want.ID]
			if !ok || c.StartLine != want.StartLine || c.EndLine != want.EndLine || c.Type != want.Type {
				t.Errorf("Go chunk %s = %+v (stored %v), want %+v", want.ID, c, ok, want)
			}
		}
	}
}

// Defends chunk IDs on the clean-parse path: two chunks with one ID fail the
// index run on the chunks table's primary key, and a moved named-chunk ID
// orphans the edges stored against it.
func TestFallback_CleanParseWindowsKeepNamedIDsAndCollideWithNone(t *testing.T) {
	sources := map[string]string{
		"a.cpp":  cleanCpp,
		"a.py":   partlyCleanPython,
		"A.java": "package p;\n\nimport java.util.List;\n\nclass A {\n    void f() {}\n}\n",
	}
	for path, src := range sources {
		fc := registeredFallback(t, path)
		chunks, reason, err := fc.ChunkWithFallback(path, []byte(src))
		if err != nil || reason != semantic.FallbackNone {
			t.Fatalf("%s: ChunkWithFallback reason=%q err=%v; want a clean parse", path, reason, err)
		}
		bare, err := fc.Unwrap().Chunk(path, []byte(src))
		if err != nil {
			t.Fatalf("%s: bare chunker: %v", path, err)
		}
		seen := map[string]bool{}
		windows := 0
		for _, ch := range chunks {
			if seen[ch.ID] {
				t.Errorf("%s: chunk ID %s appears twice", path, ch.ID)
			}
			seen[ch.ID] = true
			if ch.ID != ch.GenerateID() {
				t.Errorf("%s: chunk %q has ID %s, regenerated %s", path, ch.Name, ch.ID, ch.GenerateID())
			}
			if ch.Type == semantic.ChunkFile {
				windows++
			}
		}
		if windows == 0 {
			t.Errorf("%s: no text window for its top-level lines: %+v", path, chunks)
		}
		for _, b := range bare {
			if !seen[b.ID] {
				t.Errorf("%s: named chunk %s lost its ID %s", path, b.Name, b.ID)
			}
		}
	}
}

// partlyCleanPython parses, and its import and module-level call sit outside
// both named chunks.
const partlyCleanPython = "import os\n\ndef main():\n    helper()\n\ndef helper():\n    return os.sep\n\nmain()\n"

// registeredFallback returns the *Fallback the registry wraps path's chunker in.
func registeredFallback(t *testing.T, path string) *Fallback {
	t.Helper()
	factory := semantic.NewChunkerFactory()
	RegisterAll(factory)
	c, ok := factory.GetByExtension(path)
	if !ok {
		t.Fatalf("no chunker registered for %s", path)
	}
	fc, ok := c.(*Fallback)
	if !ok {
		t.Fatalf("chunker for %s is %T, want *Fallback", path, c)
	}
	return fc
}

// Defends call and import edges on a clean parse: the ref extractors treat a
// text window as code the grammar could not parse and write no edge inside
// it. The windows a clean parse adds hold parsed imports and module-level
// calls, so they must not cost those edges: each file below must yield the
// same edges as its bare chunker's chunks do.
func TestFallback_CleanParseWindowsKeepTheEdgesTheBareChunkerGives(t *testing.T) {
	sources := map[string]string{
		"m.py":   partlyCleanPython,
		"A.java": "package p;\n\nimport java.util.List;\n\nclass A {\n    List<String> f() { return g(); }\n    List<String> g() { return null; }\n}\n",
		"M.kt":   "import a.b.C\n\nfun ok() {\n    good()\n}\n\nfun good() {}\n",
		"lib.rs": "use std::fmt;\n\nfn a() {\n    b();\n}\n\nfn b() {}\n",
		"P.cs":   "using System.Text;\n\nclass P {\n    void A() { B(); }\n    void B() {}\n}\n",
	}
	for path, src := range sources {
		fc := registeredFallback(t, path)
		chunks, reason, err := fc.ChunkWithFallback(path, []byte(src))
		if err != nil || reason != semantic.FallbackNone {
			t.Fatalf("%s: ChunkWithFallback reason=%q err=%v; want a clean parse", path, reason, err)
		}
		bareChunks, err := fc.Unwrap().Chunk(path, []byte(src))
		if err != nil {
			t.Fatalf("%s: bare chunker: %v", path, err)
		}
		if len(chunks) == len(bareChunks) {
			t.Errorf("%s: precondition: the fallback added no window, so this proves nothing: %+v", path, chunks)
		}
		got, err := fc.ExtractRefs(path, []byte(src), chunks)
		if err != nil {
			t.Fatalf("%s: ExtractRefs: %v", path, err)
		}
		want, err := fc.Unwrap().(semantic.RefExtractor).ExtractRefs(path, []byte(src), bareChunks)
		if err != nil {
			t.Fatalf("%s: bare ExtractRefs: %v", path, err)
		}
		if len(want) == 0 {
			t.Errorf("%s: precondition: the bare chunker writes no edge", path)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: edges through the fallback = %+v, want the bare chunker's %+v", path, got, want)
		}
	}
}

// Defends `callers` against the clean-parse windows: a window is named after
// its file, and the resolver links a call only when one chunk of the caller's
// language has that name. main.py's import line becomes a window named main
// beside the function main, so app.py's call to main() would stop resolving
// and `callers main` would lose it with nothing said. A text window is never
// the target of a call.
func TestFallback_CleanParseWindowIsNotACallTarget(t *testing.T) {
	storage, mgr, dir := newPythonIndex(t)
	writePython(t, dir, "main.py", "import os\n\ndef main():\n    return os.sep\n")
	writePython(t, dir, "app.py", "from main import main\n\ndef run():\n    main()\n")
	ctx := context.Background()
	if _, err := mgr.Index(ctx, dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	all, err := storage.List(ctx, semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var mainFn string
	windows := 0
	for _, c := range all {
		switch {
		case c.Name == "main" && c.Type == semantic.ChunkFunction:
			mainFn = c.ID
		case c.Name == "main" && c.Type == semantic.ChunkFile:
			windows++
		}
	}
	if mainFn == "" || windows == 0 {
		t.Fatalf("precondition: want the function main and a window named main in main.py, got %+v", all)
	}
	callers, err := storage.GetCallersByName(ctx, "main")
	if err != nil {
		t.Fatalf("GetCallersByName: %v", err)
	}
	if len(callers) != 1 || callers[0].Name != "run" || callers[0].RefTargetID != mainFn {
		t.Errorf("callers of main = %+v, want run's call, resolved to the function main (%s)", callers, mainFn)
	}
}

// windowLanguageSources holds, per tree-sitter extension, a file that parses
// cleanly with one named chunk and one non-blank line outside it, so the file
// gets a named chunk and a text window. The JavaScript and TypeScript
// chunkers hold the whole file in a <module> chunk, so a clean parse leaves no
// line outside every chunk and they have no entry to check: an empty one.
var windowLanguageSources = map[string]string{
	"c":     "#include <stdio.h>\nint f(void) { return 0; }\n",
	"cpp":   "#include <vector>\nint f() { return 0; }\n",
	"cxx":   "#include <vector>\nint f() { return 0; }\n",
	"cc":    "#include <vector>\nint f() { return 0; }\n",
	"hpp":   "#include <vector>\nint f() { return 0; }\n",
	"hxx":   "#include <vector>\nint f() { return 0; }\n",
	"hh":    "#include <vector>\nint f() { return 0; }\n",
	"h":     "#include <vector>\nint f() { return 0; }\n",
	"cs":    "using System;\nclass A { void F() {} }\n",
	"java":  "import java.util.List;\nclass A { void f() {} }\n",
	"kt":    "package demo\nfun f() = 1\n",
	"kts":   "package demo\nfun f() = 1\n",
	"php":   "<?php\nrequire 'x.php';\nfunction f() { return 1; }\n",
	"phtml": "<?php\nrequire 'x.php';\nfunction f() { return 1; }\n",
	"php5":  "<?php\nrequire 'x.php';\nfunction f() { return 1; }\n",
	"php7":  "<?php\nrequire 'x.php';\nfunction f() { return 1; }\n",
	"py":    "import os\ndef f():\n    return 1\n",
	"pyw":   "import os\ndef f():\n    return 1\n",
	"pyi":   "import os\ndef f():\n    return 1\n",
	"rb":    "require 'x'\ndef f\n  1\nend\n",
	"rs":    "use std::io;\nfn f() {}\n",
	"js":    "",
	"jsx":   "",
	"mjs":   "",
	"cjs":   "",
	"ts":    "",
	"tsx":   "",
	"mts":   "",
	"cts":   "",
}

// Defends `search --lang`: both backends filter on the stored language, and a
// text window took the generic chunker's language, the file extension, while
// the named chunks of the same file said the chunker's own (`kt` beside
// `kotlin`, `hpp` beside `cpp`, `pyi` beside `py`). A language-filtered search
// then missed every window of the file, a gap nothing reported. Every
// extension a tree-sitter chunker claims must give its windows the language
// its named chunks carry.
func TestFallback_WindowsCarryTheNamedChunksLanguage(t *testing.T) {
	factory := semantic.NewChunkerFactory()
	RegisterAll(factory)
	for _, ext := range factory.SupportedExtensions() {
		src, ok := windowLanguageSources[ext]
		if !ok {
			t.Errorf("extension %q has no source in windowLanguageSources; add one", ext)
			continue
		}
		if src == "" {
			continue
		}
		c, _ := factory.GetChunker(ext)
		fc, ok := c.(*Fallback)
		if !ok {
			continue
		}
		path := "demo." + ext
		chunks, reason, err := fc.ChunkWithFallback(path, []byte(src))
		if err != nil || reason != semantic.FallbackNone {
			t.Errorf("%s: ChunkWithFallback = %v, %v; want a clean parse", path, reason, err)
			continue
		}
		var named, windows []semantic.Chunk
		for _, ch := range chunks {
			if ch.Type == semantic.ChunkFile && ch.Name == "demo" {
				windows = append(windows, ch)
			} else {
				named = append(named, ch)
			}
		}
		if len(named) == 0 || len(windows) == 0 {
			t.Errorf("%s: got %d named chunks and %d windows, want both: %+v", path, len(named), len(windows), chunks)
			continue
		}
		for _, w := range windows {
			if w.Language != named[0].Language {
				t.Errorf("%s: window at line %d has language %q, named chunk %q has %q", path, w.StartLine, w.Language, named[0].Name, named[0].Language)
			}
		}
	}
}

// Defends the failed-parse path of the same gap: a file with no named chunk
// at all is windowed whole, and its windows must still say the chunker's
// language, not the extension, so they are found under `--lang kotlin`.
func TestFallback_UnparseableFileWindowsCarryTheChunkersLanguage(t *testing.T) {
	factory := semantic.NewChunkerFactory()
	RegisterAll(factory)
	for path, want := range map[string]string{"broken.kts": "kotlin", "broken.pyi": "py", "broken.hpp": "cpp", "broken.php5": "php"} {
		c, _ := factory.GetChunker(strings.TrimPrefix(filepath.Ext(path), "."))
		fc := c.(*Fallback)
		// The `<?php` tag makes PHP read the rest as code; without it the line is
		// HTML text and parses.
		chunks, reason, err := fc.ChunkWithFallback(path, []byte("<?php\n}}} ((( @@@ ???\n"))
		if err != nil || reason == semantic.FallbackNone {
			t.Fatalf("%s: ChunkWithFallback = %v, %v; want a fallback", path, reason, err)
		}
		for _, ch := range chunks {
			if ch.Language != want {
				t.Errorf("%s: chunk %q at line %d has language %q, want %q", path, ch.Name, ch.StartLine, ch.Language, want)
			}
		}
	}
}

// Defends against a near-empty chunk in every PHP file (debt row
// 26f3bc0a5ee741db): a `<?php` line followed by a blank line was a window of
// its own holding only the open tag, embedded and returned as a search hit
// with nothing in it. The tag beside real uncovered code is kept with that
// code, and the skip is PHP's alone: the same line in a Python file is code
// the grammar could not parse and must stay in the index.
func TestFallback_PHPOpenTagAloneGetsNoWindow(t *testing.T) {
	php := registeredFallback(t, "a.php")
	chunks, _, err := php.ChunkWithFallback("a.php", []byte("<?php\n\nfunction f(){}"))
	if err != nil {
		t.Fatalf("ChunkWithFallback: %v", err)
	}
	for _, c := range chunks {
		if strings.TrimSpace(c.Content) == "<?php" {
			t.Errorf("chunk %d-%d holds only the PHP open tag: %+v", c.StartLine, c.EndLine, c)
		}
	}
	if len(chunks) != 1 || chunks[0].Name != "f" {
		t.Errorf("chunks = %+v, want only the named function f", chunks)
	}

	chunks, _, err = php.ChunkWithFallback("b.php", []byte("<?php\nrequire 'x.php';\n\nfunction f(){}"))
	if err != nil {
		t.Fatalf("ChunkWithFallback: %v", err)
	}
	if len(chunks) != 2 || chunks[0].Type != semantic.ChunkFile || chunks[0].Content != "<?php\nrequire 'x.php';" {
		t.Errorf("chunks = %+v, want the tag and its require kept in one window beside f", chunks)
	}

	py := registeredFallback(t, "a.py")
	chunks, _, err = py.ChunkWithFallback("a.py", []byte("<?php\n\ndef f():\n    return 1\n"))
	if err != nil {
		t.Fatalf("ChunkWithFallback: %v", err)
	}
	kept := false
	for _, c := range chunks {
		kept = kept || (c.Type == semantic.ChunkFile && strings.TrimSpace(c.Content) == "<?php")
	}
	if !kept {
		t.Errorf("Python chunks = %+v, want the unparsed `<?php` line kept as a window", chunks)
	}
}

// countingRefStub is a refStub that counts its Chunk calls and keeps the
// chunks its ref walk was handed, so a test can see both how often the file
// was parsed and which chunks the edges were read from.
type countingRefStub struct {
	stubChunker
	calls atomic.Int64
	mu    sync.Mutex
	seen  []semantic.Chunk
}

func (s *countingRefStub) Chunk(path string, content []byte) ([]semantic.Chunk, error) {
	s.calls.Add(1)
	return s.stubChunker.Chunk(path, content)
}

func (s *countingRefStub) ExtractRefs(_ string, _ []byte, chunks []semantic.Chunk) ([]semantic.ChunkRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append([]semantic.Chunk(nil), chunks...)
	return nil, nil
}

// countedSource has a function on line 2 and an import on line 1 that no
// chunk covers, so the fallback adds a window for line 1 whatever the parse.
const countedSource = "import os\ndef f(): pass\n"

func countedFunction(path string) semantic.Chunk {
	c := semantic.Chunk{FilePath: path, Name: "f", Type: semantic.ChunkFunction, StartLine: 2, EndLine: 2, Content: "def f(): pass"}
	c.ID = c.GenerateID()
	return c
}

// Defends the parse budget against being spent twice (debt row
// 1b9c0cf6ae4f7306): ExtractRefs chunked every file that had a text window
// once more to tell a clean parse from a failed one, so each such file was
// parsed twice, and one that hit the parse budget spent it twice. The index
// sets ContentHash on every chunk between the two calls, as here. The chunks
// the ref walk reads must be the ones it read before: a clean parse's windows
// taken out, a failed parse's kept.
func TestFallback_ExtractRefsDoesNotParseAgain(t *testing.T) {
	cases := map[string]struct {
		err         error
		keepWindows bool
	}{
		"clean":         {nil, false},
		"parse error":   {ErrParseTree, true},
		"parse budget":  {fmt.Errorf("%w: %w", ErrParseBudget, ErrParseTree), true},
		"chunker error": {errors.New("grammar blew up"), true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			stub := &countingRefStub{stubChunker: stubChunker{chunks: []semantic.Chunk{countedFunction("x.stub")}, err: c.err}}
			fc := WithFallback(stub)
			chunks, _, err := fc.ChunkWithFallback("x.stub", []byte(countedSource))
			if err != nil {
				t.Fatalf("ChunkWithFallback: %v", err)
			}
			if !hasWindow(chunks) {
				t.Fatalf("precondition: no text window, so ExtractRefs would never parse: %+v", chunks)
			}
			for i := range chunks {
				chunks[i].ContentHash = chunks[i].ComputeContentHash()
			}
			if _, err := fc.ExtractRefs("x.stub", []byte(countedSource), chunks); err != nil {
				t.Fatalf("ExtractRefs: %v", err)
			}
			if n := stub.calls.Load(); n != 1 {
				t.Errorf("inner Chunk ran %d times across ChunkWithFallback and ExtractRefs, want 1", n)
			}
			if got := hasWindow(stub.seen); got != c.keepWindows {
				t.Errorf("ref walk saw a window = %v, want %v: %+v", got, c.keepWindows, stub.seen)
			}
		})
	}
}

// Defends edges against a parse outcome from other content: the index reads
// the file again before it extracts refs, and the file can change in between.
// An outcome kept for the old content must not decide which windows the new
// content's ref walk reads; the new content is parsed instead.
func TestFallback_ExtractRefsParsesContentItWasNotChunkedWith(t *testing.T) {
	stub := &countingRefStub{stubChunker: stubChunker{chunks: []semantic.Chunk{countedFunction("x.stub")}}}
	fc := WithFallback(stub)
	chunks, _, err := fc.ChunkWithFallback("x.stub", []byte(countedSource))
	if err != nil {
		t.Fatalf("ChunkWithFallback: %v", err)
	}
	stub.err = ErrParseTree
	if _, err := fc.ExtractRefs("x.stub", []byte(countedSource+"while True print(\n"), chunks); err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	if n := stub.calls.Load(); n != 2 {
		t.Errorf("inner Chunk ran %d times, want 2: the changed content must be parsed", n)
	}
	if !hasWindow(stub.seen) {
		t.Errorf("ref walk saw no window although the new content failed to parse: %+v", stub.seen)
	}
}

// Defends memory on a long index run: a parse outcome is kept from Chunk until
// ExtractRefs reads it, and a caller that never extracts refs (a storage with
// no refs table, chunk-only callers) never reads it. What is kept must stay
// bounded, and an outcome that was read must go.
func TestFallback_ParseOutcomesStayBounded(t *testing.T) {
	stub := &countingRefStub{}
	fc := WithFallback(stub)
	for i := 0; i < maxParseOutcomes+10; i++ {
		path := fmt.Sprintf("f%d.stub", i)
		stub.chunks = []semantic.Chunk{countedFunction(path)}
		if _, _, err := fc.ChunkWithFallback(path, []byte(countedSource)); err != nil {
			t.Fatalf("ChunkWithFallback: %v", err)
		}
	}
	if n := len(fc.parses); n > maxParseOutcomes {
		t.Errorf("kept %d parse outcomes, want at most %d", n, maxParseOutcomes)
	}

	fc = WithFallback(stub)
	chunks, _, _ := fc.ChunkWithFallback("x.stub", []byte(countedSource))
	if _, err := fc.ExtractRefs("x.stub", []byte(countedSource), chunks); err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	if n := len(fc.parses); n != 0 {
		t.Errorf("kept %d parse outcomes after ExtractRefs read the only one, want 0", n)
	}

	plain := WithFallback(&stubChunker{chunks: []semantic.Chunk{countedFunction("x.stub")}})
	if _, _, err := plain.ChunkWithFallback("x.stub", []byte(countedSource)); err != nil {
		t.Fatalf("ChunkWithFallback: %v", err)
	}
	if n := len(plain.parses); n != 0 {
		t.Errorf("kept %d parse outcomes for a chunker that extracts no refs, want 0: nothing would read them", n)
	}
}

// Defends the memo under -race: the registry shares one Fallback per language,
// so files can be chunked and their refs extracted from several goroutines.
func TestFallback_ParseOutcomesAreSafeAcrossGoroutines(t *testing.T) {
	fc := WithFallback(&countingRefStub{stubChunker: stubChunker{chunks: []semantic.Chunk{countedFunction("x.stub")}}})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			path := fmt.Sprintf("f%d.stub", i)
			chunks, _, _ := fc.ChunkWithFallback(path, []byte(countedSource))
			_, _ = fc.ExtractRefs(path, []byte(countedSource), chunks)
		}(i)
	}
	wg.Wait()
}
