package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	treesitter "github.com/samestrin/llm-semantic-axi/v2/internal/semantic/treesitter"
)

func TestSelectFilesSelectsSortsAndTruncates(t *testing.T) {
	root := t.TempDir()
	// Files that must be selected (in bytewise order: a.py, b.py, sub/d.py, sub/e.pyw).
	writePath(t, root, "b.py")
	writePath(t, root, "a.py")
	writePath(t, root, filepath.Join("sub", "e.pyw"))
	writePath(t, root, filepath.Join("sub", "d.py"))
	// Files that must be ignored: other extension, and a case-mismatched one.
	writePath(t, root, "c.txt")
	writePath(t, root, "A.PY")

	spec := findLanguage(t, "python")
	got, err := selectFiles(root, spec, 300)
	if err != nil {
		t.Fatalf("selectFiles: %v", err)
	}
	want := []string{"a.py", "b.py", "sub/d.py", "sub/e.pyw"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("selectFiles = %v, want %v", got, want)
	}
}

func TestSelectFilesLimitsToFirstN(t *testing.T) {
	root := t.TempDir()
	writePath(t, root, "b.py")
	writePath(t, root, "a.py")
	writePath(t, root, "c.py")

	spec := findLanguage(t, "python")
	got, err := selectFiles(root, spec, 2)
	if err != nil {
		t.Fatalf("selectFiles: %v", err)
	}
	want := []string{"a.py", "b.py"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("selectFiles = %v, want %v", got, want)
	}
}

func TestListHashIsDeterministic(t *testing.T) {
	// SHA-256 of the empty string, proving listHash hashes the newline-joined
	// list of paths and nothing else.
	if got := listHash(nil); got != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("listHash(nil) = %q, want empty-input SHA-256", got)
	}

	h1 := listHash([]string{"a.py", "b.py"})
	if h1 != listHash([]string{"a.py", "b.py"}) {
		t.Fatalf("listHash not deterministic")
	}
	// Order matters: a different order must change the hash.
	if h1 == listHash([]string{"b.py", "a.py"}) {
		t.Fatalf("listHash ignores path order")
	}
}

func TestHasParseErrorDistinguishesGoodAndBadPython(t *testing.T) {
	lang := grammars.PythonLanguage()

	good, err := hasParseError([]byte("def f(x):\n    return x\n"), lang)
	if err != nil {
		t.Fatalf("hasParseError(good): %v", err)
	}
	if good {
		t.Fatalf("valid Python reported as a parse error")
	}

	// An unclosed parameter list is not recoverable and yields ERROR nodes.
	bad, err := hasParseError([]byte("def f(:\n"), lang)
	if err != nil {
		t.Fatalf("hasParseError(bad): %v", err)
	}
	if !bad {
		t.Fatalf("invalid Python not reported as a parse error")
	}
}

// TestErroredFilesListsOnlyErrorFiles defends the error filter under
// erroredFiles: the ERROR count the tool prints is len(erroredFiles(...)), so
// this fixture (two valid and one broken Python file) must yield exactly one
// errored path. Breaking the filter — counting clean files or dropping errored
// ones — turns this red.
func TestErroredFilesListsOnlyErrorFiles(t *testing.T) {
	root := t.TempDir()
	goods := []string{"good1.py", "good2.py"}
	bad := "bad.py"

	for _, p := range goods {
		if err := os.WriteFile(filepath.Join(root, p), []byte("def f(x):\n    return x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, bad), []byte("def f(:\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	spec := findLanguage(t, "python")
	errored, err := erroredFiles(root, append(append([]string{}, goods...), bad), spec)
	if err != nil {
		t.Fatalf("erroredFiles: %v", err)
	}
	if len(errored) != 1 {
		t.Fatalf("len(erroredFiles(...)) = %d, want 1", len(errored))
	}
}

// TestLanguageSpecsMirrorChunkers locks the extension sets and grammar mapping
// to the repo's tree-sitter chunkers, for every one of them. The extension
// expectations are derived from each chunker's SupportedExtensions(), so a
// chunker that gains or drops an extension without this tool following it
// fails here loudly instead of silently skewing the measurement against a
// corpus the index would never parse. The grammars stay pinned: which grammar
// parses which extension is the tool's own mapping, and a wrong pick there
// changes the ERROR rate it measures.
//
// The registry check at the end is what makes an omitted language fail: every
// extension the tree-sitter registry hands out must belong to exactly one tool
// language whose chunker is the one the registry routes that extension to. A
// chunker registered tomorrow without a row here, or a header (.h) measured by
// the C spec while the index parses it with the C++ chunker, turns this red.
//
// A language marked pendingChunker has no chunker to mirror, so it is left out
// by name. Its extensions get no owner, so the registry check turns red if its
// chunker is registered while the marker is still set.
func TestLanguageSpecsMirrorChunkers(t *testing.T) {
	byName := make(map[string]languageSpec, len(languages))
	for _, l := range languages {
		if _, dup := byName[l.name]; dup {
			t.Fatalf("language %q appears twice in languages", l.name)
		}
		byName[l.name] = l
	}
	pending := pendingLanguages()
	for _, l := range pending {
		delete(byName, l.name)
	}

	py, ts, tsx, js, rs := grammars.PythonLanguage(), grammars.TypescriptLanguage(), grammars.TsxLanguage(), grammars.JavascriptLanguage(), grammars.RustLanguage()
	java, cs, kt, php, rb := grammars.JavaLanguage(), grammars.CSharpLanguage(), grammars.KotlinLanguage(), grammars.PhpLanguage(), grammars.RubyLanguage()
	c, cpp := grammars.CLanguage(), grammars.CppLanguage()

	// The expectation for each language is the chunker's own answer, not a
	// copy of it typed into this file: adding an extension to a chunker without
	// updating the tool must turn this test red. grammar must name every
	// extension the chunker registers, so a new extension also needs a pinned
	// grammar here.
	cases := []struct {
		name    string
		chunker semantic.Chunker
		grammar map[string]*gotreesitter.Language
	}{
		{"python", treesitter.NewPythonChunker(), map[string]*gotreesitter.Language{"py": py, "pyw": py, "pyi": py}},
		{"typescript", treesitter.NewTypeScriptChunker(), map[string]*gotreesitter.Language{"ts": ts, "tsx": tsx, "mts": ts, "cts": ts}},
		{"javascript", treesitter.NewJSChunker(), map[string]*gotreesitter.Language{"js": js, "jsx": js, "mjs": js, "cjs": js}},
		{"rust", treesitter.NewRustChunker(), map[string]*gotreesitter.Language{"rs": rs}},
		{"java", treesitter.NewJavaChunker(), map[string]*gotreesitter.Language{"java": java}},
		{"csharp", treesitter.NewCSharpChunker(), map[string]*gotreesitter.Language{"cs": cs}},
		{"kotlin", treesitter.NewKotlinChunker(), map[string]*gotreesitter.Language{"kt": kt, "kts": kt}},
		{"php", treesitter.NewPHPChunker(), map[string]*gotreesitter.Language{"php": php, "phtml": php, "php5": php, "php7": php}},
		{"ruby", treesitter.NewRubyChunker(), map[string]*gotreesitter.Language{"rb": rb}},
		{"c", treesitter.NewCChunker(), map[string]*gotreesitter.Language{"c": c}},
		{"cpp", treesitter.NewCppChunker(), map[string]*gotreesitter.Language{"cpp": cpp, "cxx": cpp, "cc": cpp, "hpp": cpp, "hxx": cpp, "hh": cpp, "h": cpp}},
	}

	// owner maps each extension to the chunker type the tool's case says
	// parses it, for the registry check below.
	owner := make(map[string]reflect.Type)
	for _, tc := range cases {
		spec, ok := byName[tc.name]
		if !ok {
			t.Errorf("language %q missing from languages", tc.name)
			continue
		}
		// Compare as sorted sets: the extension lists are registry keys, not
		// ordered data, so a reordering in either place is not a divergence.
		chunkerExts := tc.chunker.SupportedExtensions()
		if got, want := sortedExts(spec.exts), sortedExts(chunkerExts); !reflect.DeepEqual(got, want) {
			t.Errorf("%s extensions = %v, want the chunker's %v", tc.name, spec.exts, chunkerExts)
		}
		for _, ext := range chunkerExts {
			want, ok := tc.grammar[ext]
			if !ok {
				t.Errorf("%s: chunker extension %q has no pinned grammar in this test", tc.name, ext)
				continue
			}
			if got := spec.grammarFor(ext); got != want {
				t.Errorf("%s: grammarFor(%q) is not the expected grammar", tc.name, ext)
			}
			owner[ext] = reflect.TypeOf(tc.chunker)
		}
	}
	if len(byName) != len(cases) {
		t.Errorf("languages has %d entries with a chunker, this test pins %d; a tool language without a chunker row here is unverified", len(byName), len(cases))
	}

	// The registry is the index's own routing. Each extension it serves must
	// be measured by the tool, by the spec whose chunker the registry picks.
	factory := semantic.NewChunkerFactory()
	treesitter.RegisterAll(factory)
	registered := factory.SupportedExtensions()
	if len(registered) == 0 {
		t.Fatalf("tree-sitter registry registered no extensions")
	}
	for _, ext := range registered {
		ch, _ := factory.GetChunker(ext)
		if fb, ok := ch.(*treesitter.Fallback); ok {
			ch = fb.Unwrap()
		}
		want, ok := owner[ext]
		if !ok {
			t.Errorf("registry routes %q to %T, but no tool language measures it", ext, ch)
			continue
		}
		if got := reflect.TypeOf(ch); got != want {
			t.Errorf("registry routes %q to %v, but the tool measures it as %v", ext, got, want)
		}
	}
	if len(owner) != len(registered) {
		t.Errorf("tool measures %d extensions, registry serves %d", len(owner), len(registered))
	}
}

// TestPendingChunkerMarksOnlyUnregisteredLanguages defends the marker that
// takes a language out of TestLanguageSpecsMirrorChunkers: it may be set only
// while no chunker is registered for the language. A marker left behind once
// the chunker lands, or put on a language the index already parses, would hide
// that language's extensions and grammar from the mirror check.
func TestPendingChunkerMarksOnlyUnregisteredLanguages(t *testing.T) {
	factory := semantic.NewChunkerFactory()
	treesitter.RegisterAll(factory)
	if len(factory.SupportedExtensions()) == 0 {
		t.Fatalf("tree-sitter registry registered no extensions")
	}
	for _, l := range pendingLanguages() {
		for _, ext := range l.exts {
			if ch, ok := factory.GetChunker(ext); ok {
				t.Errorf("%s is marked pendingChunker, but the registry routes %q to %T; remove the marker", l.name, ext, ch)
			}
		}
	}
}

// TestSelectFilesHonoursHeaderOwnership defends C/C++ header ownership: the
// index parses .h with the C++ chunker, so the C corpus must not pick headers
// up (that would measure them with the wrong grammar) and the C++ corpus must.
func TestSelectFilesHonoursHeaderOwnership(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"a.c", "a.h", "b.cc", "b.cpp", "b.cxx", "b.hh", "b.hpp", "b.hxx"} {
		writePath(t, root, p)
	}

	gotC, err := selectFiles(root, findLanguage(t, "c"), 300)
	if err != nil {
		t.Fatalf("selectFiles(c): %v", err)
	}
	if want := []string{"a.c"}; !reflect.DeepEqual(gotC, want) {
		t.Fatalf("c selected %v, want %v", gotC, want)
	}

	gotCpp, err := selectFiles(root, findLanguage(t, "cpp"), 300)
	if err != nil {
		t.Fatalf("selectFiles(cpp): %v", err)
	}
	if want := []string{"a.h", "b.cc", "b.cpp", "b.cxx", "b.hh", "b.hpp", "b.hxx"}; !reflect.DeepEqual(gotCpp, want) {
		t.Fatalf("cpp selected %v, want %v", gotCpp, want)
	}
}

// TestSelectFilesTakesEveryPHPExtension defends PHP's extension set: the index
// chunks .phtml, .php5 and .php7 as PHP, so a corpus that measured only .php
// would understate how many of the files the index parses fail.
func TestSelectFilesTakesEveryPHPExtension(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"a.php", "b.phtml", "c.php5", "d.php7", "e.php4", "f.inc"} {
		writePath(t, root, p)
	}
	got, err := selectFiles(root, findLanguage(t, "php"), 300)
	if err != nil {
		t.Fatalf("selectFiles: %v", err)
	}
	if want := []string{"a.php", "b.phtml", "c.php5", "d.php7"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("php selected %v, want %v", got, want)
	}
}

// TestRunCountsErrorsForEveryLanguage drives run() once per language against a
// local fixture corpus of one valid and one broken file, so every flag exists,
// every language reaches its grammar, and the count is the broken file alone.
// A language wired to the wrong grammar would flag the valid file too; one
// whose broken sample parsed clean would print a 0 that reads like success.
func TestRunCountsErrorsForEveryLanguage(t *testing.T) {
	fixtures := map[string]struct{ ext, good, bad string }{
		"python":     {"py", "def f(x):\n    return x\n", "def f(:\n"},
		"typescript": {"ts", "function f(x: number): number { return x; }\n", "function f(x: number { return x; }\n"},
		"javascript": {"js", "function f(x) { return x; }\n", "function f(x { return x; }\n"},
		"rust":       {"rs", "fn f(x: i32) -> i32 { x }\n", "fn f(x: i32 -> i32 { x }\n"},
		"java":       {"java", "class A { int f(int x) { return x; } }\n", "class A { int f(int x { return x; } }\n"},
		"csharp":     {"cs", "class A { int F(int x) { return x; } }\n", "class A { int F(int x { return x; } }\n"},
		"kotlin":     {"kt", "fun f(x: Int): Int { return x }\n", "fun f(x: Int: Int { return x }\n"},
		"php":        {"php", "<?php\nfunction f($x) { return $x; }\n", "<?php\nfunction f($x { return $x; }\n"},
		"ruby":       {"rb", "def f(x)\n  x\nend\n", "def f(x\n  x\nend end\n"},
		"c":          {"c", "int f(int x) { return x; }\n", "int f(int x { return x; }\n"},
		"cpp":        {"cpp", "int f(int x) { return x; }\n", "int f(int x { return x; }\n"},
		"swift":      {"swift", "func f(x: Int) -> Int { return x }\n", "func f(x: Int -> Int { return x }\n"},
	}
	if len(fixtures) != len(languages) {
		t.Fatalf("fixtures cover %d languages, tool has %d", len(fixtures), len(languages))
	}
	for _, spec := range languages {
		fx, ok := fixtures[spec.name]
		if !ok {
			t.Errorf("no fixture for language %q", spec.name)
			continue
		}
		t.Run(spec.name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, "good."+fx.ext, []byte(fx.good))
			writeFile(t, root, "bad."+fx.ext, []byte(fx.bad))

			var stdout, stderr bytes.Buffer
			if code := run([]string{"-" + spec.name, root}, &stdout, &stderr); code != 0 {
				t.Fatalf("run() = %d, want 0; stderr=%q", code, stderr.String())
			}
			lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
			if len(lines) != 2 {
				t.Fatalf("want header + 1 row, got %q", stdout.String())
			}
			fields := strings.Fields(lines[1])
			if fields[0] != spec.name {
				t.Fatalf("row language = %q, want %q", fields[0], spec.name)
			}
			if want := listHash([]string{"bad." + fx.ext, "good." + fx.ext}); fields[3] != want {
				t.Fatalf("row hash = %q, want %q", fields[3], want)
			}
			if fields[len(fields)-1] != "1" {
				t.Fatalf("row errors = %q, want 1 (only the broken file): %q", fields[len(fields)-1], lines[1])
			}
		})
	}
}

// TestRunNoRootsNamesEveryFlag keeps the no-roots help in step with the
// languages: a flag the message omits is one an operator re-running the
// benchmark will not know to pass.
func TestRunNoRootsNamesEveryFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	run(nil, &stdout, &stderr)
	for _, spec := range languages {
		if !strings.Contains(stderr.String(), "-"+spec.name) {
			t.Errorf("no-roots message does not name -%s: %q", spec.name, stderr.String())
		}
	}
}

func TestGotreesitterVersionIsRecorded(t *testing.T) {
	// The test binary always depends on gotreesitter, so the version must be a
	// non-empty, non-"unknown" value.
	if v := gotreesitterVersion(); v == "" || v == "unknown" {
		t.Fatalf("gotreesitterVersion() = %q, want a real module version", v)
	}
}

// findLanguage returns the language spec with the given name.
func findLanguage(t *testing.T, name string) languageSpec {
	t.Helper()
	for _, l := range languages {
		if l.name == name {
			return l
		}
	}
	t.Fatalf("language %q not found", name)
	return languageSpec{}
}

// pendingLanguages returns the specs marked as having no registered chunker yet.
func pendingLanguages() []languageSpec {
	var out []languageSpec
	for _, l := range languages {
		if l.pendingChunker {
			out = append(out, l)
		}
	}
	return out
}

// sortedExts returns a sorted copy of exts, so extension lists can be compared
// as sets: their order is not part of what the tool or the registry depends on.
func sortedExts(exts []string) []string {
	out := append([]string(nil), exts...)
	sort.Strings(out)
	return out
}

// writePath creates an empty file at the given slash-separated path under root.
func writePath(t *testing.T, root, rel string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeFile writes content to the given slash-separated path under root.
func writeFile(t *testing.T, root, rel string, content []byte) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRunMeasuresAndPrintsTableRow drives run() against a real t.TempDir()
// corpus and asserts the emitted row carries the root, the exact gotreesitter
// version, a 64-hex file-list hash, and the correct ERROR count. It exercises
// the flag handling and table output that main() wraps.
func TestRunMeasuresAndPrintsTableRow(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "a.py", []byte("def f(x):\n    return x\n"))

	var stdout, stderr bytes.Buffer
	if code := run([]string{"-python", root}, &stdout, &stderr); code != 0 {
		t.Fatalf("run() = %d, want 0; stderr=%q", code, stderr.String())
	}

	out := stdout.String()
	if !strings.Contains(out, "python") {
		t.Fatalf("output missing language: %q", out)
	}
	if !strings.Contains(out, root) {
		t.Fatalf("output missing root %q: %q", root, out)
	}
	if v := gotreesitterVersion(); !strings.Contains(out, v) {
		t.Fatalf("output missing gotreesitter version %q: %q", v, out)
	}
	// The file-list hash column is the SHA-256 of the selected path list, and
	// must be present as a 64-character hex value.
	if !strings.Contains(out, listHash([]string{"a.py"})) {
		t.Fatalf("output missing file-list hash: %q", out)
	}
	if !strings.Contains(out, " 0\n") {
		t.Fatalf("output missing zero error count: %q", out)
	}
}

// TestRunFilesListsOnlyErroredPaths defends -files: finding which files flip
// between gotreesitter versions used to need a shell loop over the corpus,
// because the table prints only a count. With -files the run names exactly the
// errored paths, root-relative and slash-normalised, after the table, and a
// clean file is never listed. Without the flag the output must stay
// byte-identical to the plain table, so existing recorded runs still compare.
func TestRunFilesListsOnlyErroredPaths(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "pkg/bad.py", []byte("def f(:\n"))
	writeFile(t, root, "pkg/good.py", []byte("def f(x):\n    return x\n"))

	var plain, plainErr bytes.Buffer
	if code := run([]string{"-python", root}, &plain, &plainErr); code != 0 {
		t.Fatalf("run() without -files = %d, want 0; stderr=%q", code, plainErr.String())
	}
	var want bytes.Buffer
	if err := printTable(&want, []row{{
		language: "python",
		root:     root,
		hash:     listHash([]string{"pkg/bad.py", "pkg/good.py"}),
		errors:   1,
	}}, gotreesitterVersion()); err != nil {
		t.Fatal(err)
	}
	if plain.String() != want.String() {
		t.Fatalf("output without -files changed:\ngot  %q\nwant %q", plain.String(), want.String())
	}

	var withFiles, filesErr bytes.Buffer
	if code := run([]string{"-files", "-python", root}, &withFiles, &filesErr); code != 0 {
		t.Fatalf("run() with -files = %d, want 0; stderr=%q", code, filesErr.String())
	}
	wantFiles := want.String() + "\npython errored files (1):\n  pkg/bad.py\n"
	if withFiles.String() != wantFiles {
		t.Fatalf("-files output:\ngot  %q\nwant %q", withFiles.String(), wantFiles)
	}
}

// TestRunFilesListsEveryLanguageInSelectionOrder defends the per-language
// layout of -files: each measured language gets its own section in flag-table
// order, its paths in the bytewise selection order, and a language with no
// errored file says "none" rather than vanishing, so an empty list cannot be
// mistaken for a language that was not measured.
func TestRunFilesListsEveryLanguageInSelectionOrder(t *testing.T) {
	py := t.TempDir()
	writeFile(t, py, "z.py", []byte("def f(:\n"))
	writeFile(t, py, "a/b.py", []byte("class (:\n"))
	writeFile(t, py, "m.py", []byte("x = 1\n"))
	rb := t.TempDir()
	writeFile(t, rb, "ok.rb", []byte("def f\n  1\nend\n"))

	var stdout, stderr bytes.Buffer
	if code := run([]string{"-files", "-ruby", rb, "-python", py}, &stdout, &stderr); code != 0 {
		t.Fatalf("run() = %d, want 0; stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	_, files, ok := strings.Cut(out, "\n\n")
	if !ok {
		t.Fatalf("no -files section after the table: %q", out)
	}
	want := "python errored files (2):\n  a/b.py\n  z.py\nruby errored files (0): none\n"
	if files != want {
		t.Fatalf("-files section:\ngot  %q\nwant %q", files, want)
	}
}

// TestRunNoRootsExitsTwo locks the "no corpus roots given" error path: a run
// with no language flags must fail with exit code 2 rather than print an empty
// table that reads like a successful zero-error measurement.
func TestRunNoRootsExitsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(nil, &stdout, &stderr); code != 2 {
		t.Fatalf("run() = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "no language corpus roots given") {
		t.Fatalf("stderr missing no-roots message: %q", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout not empty on the no-roots error path: %q", stdout.String())
	}
}

// TestRunUnreadableRootExitsOne locks the per-language error path: a root that
// cannot be walked must fail with exit code 1 and name the language.
func TestRunUnreadableRootExitsOne(t *testing.T) {
	var stdout, stderr bytes.Buffer
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if code := run([]string{"-python", missing}, &stdout, &stderr); code != 1 {
		t.Fatalf("run() = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "python:") {
		t.Fatalf("stderr missing language prefix: %q", stderr.String())
	}
}

// TestRunNoMatchingFilesExitsOne locks the empty-selection error: a valid root
// that contains no file of the language's extensions must fail rather than
// print a 0-error row whose empty-list hash reads like a real measurement.
func TestRunNoMatchingFilesExitsOne(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "readme.txt", []byte("no rust here"))

	var stdout, stderr bytes.Buffer
	if code := run([]string{"-rust", root}, &stdout, &stderr); code != 1 {
		t.Fatalf("run() = %d, want 1; stdout=%q", code, stdout.String())
	}
	if !strings.Contains(stderr.String(), "no files with extensions rs") {
		t.Fatalf("stderr missing empty-selection message: %q", stderr.String())
	}
	if !strings.Contains(stderr.String(), root) {
		t.Fatalf("stderr missing the root in the empty-selection message: %q", stderr.String())
	}
}

// TestPrintTableVersionFallback locks the per-row version fallback plus column
// alignment: rows without their own version inherit the build version, rows
// with one keep it, and every row lands in the same five columns.
func TestPrintTableVersionFallback(t *testing.T) {
	rows := []row{
		{language: "python", root: "/p", version: "", hash: "aaaa", errors: 37},
		{language: "rust", root: "/r", version: "v9.9.9", hash: "bbbb", errors: 4},
	}
	var buf bytes.Buffer
	if err := printTable(&buf, rows, "v0.13.4"); err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("printTable wrote %d lines, want 3 (header + 2 rows): %q", len(lines), buf.String())
	}
	// The empty-version row inherits the build version, the other does not.
	if !strings.Contains(lines[1], "v0.13.4") {
		t.Fatalf("empty-version row did not inherit v0.13.4: %q", lines[1])
	}
	if strings.Contains(lines[1], "v9.9.9") {
		t.Fatalf("empty-version row leaked the other row's version: %q", lines[1])
	}
	if !strings.Contains(lines[2], "v9.9.9") {
		t.Fatalf("custom-version row did not keep v9.9.9: %q", lines[2])
	}
	// Header and every data row align on the same five columns; the data-row
	// cells contain no spaces, so whitespace splitting yields exactly five.
	for _, want := range []string{"LANGUAGE", "ROOT", "GOTREESITTER", "SHA256 (file list)", "ERRORS"} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("header missing %q: %q", want, lines[0])
		}
	}
	for i, ln := range lines[1:] {
		if n := len(strings.Fields(ln)); n != 5 {
			t.Fatalf("data line %d has %d fields, want 5: %q", i+1, n, ln)
		}
	}
}

// TestTreeErroredMirrorsTreeError locks the ErrParseTree condition this
// measurement counts. The stoppedEarly half is the part other tests do not
// reach: deleting it must flip the (false, true) case to false and fail this
// test, so a parse the parser did not finish can never be reported as clean.
func TestTreeErroredMirrorsTreeError(t *testing.T) {
	if treeErrored(false, false) {
		t.Fatalf("clean completed parse (no ERROR, not stopped) counted as errored")
	}
	if !treeErrored(true, false) {
		t.Fatalf("root ERROR nodes not counted as errored")
	}
	if !treeErrored(false, true) {
		t.Fatalf("parse stopped early without ERROR nodes not counted as errored")
	}
	if !treeErrored(true, true) {
		t.Fatalf("ERROR + stopped-early not counted as errored")
	}
}

// TestHasParseErrorWithFlagsStoppedEarlyParse proves the real parse path can
// reach the stoppedEarly half of the ErrParseTree condition, and that the
// stop is the *only* thing reporting it: the parse below stops part-way
// through input that has no error nodes, so the stoppedEarly half of
// treeErrored is the only reason hasParseErrorWith reports a failure. Delete
// that half and this test must go red.
//
// The stop is deterministic, not a wall clock: the parser's iteration limit
// (gotreesitter v0.58.0 ParseWorkLimits.IterationLimit) stops the parse after
// a fixed number of parser iterations, on every host, every run. v0.58.0 marks
// a cancelled or timed-out tree as an ERROR at any point, so the cancellation
// flag the test used on v0.13.4 can no longer produce a clean, unfinished
// tree. An iteration limit of 8 on this source stops with the first
// assignment built and no error node (7 to 9 all do), which only the
// stoppedEarly half can report.
func TestHasParseErrorWithFlagsStoppedEarlyParse(t *testing.T) {
	src := []byte("x = 1\ny = 2\n")

	parser := gotreesitter.NewParser(grammars.PythonLanguage())
	parser.SetParseWorkLimits(gotreesitter.ParseWorkLimits{IterationLimit: 8})

	// Prove the parse really stops early, and that the stop is the only error
	// signal: a stopped tree that also carries error nodes would make the
	// assertion below pass even without the stoppedEarly half, so that shape
	// fails loudly here instead.
	probe, err := parser.Parse(src)
	if err != nil {
		t.Fatalf("probe parse: %v", err)
	}
	stopped := probe.ParseStoppedEarly()
	hasError := probe.RootNode().HasError()
	probe.Release()
	if !stopped {
		t.Fatalf("probe parse did not stop early; the iteration limit is not effective")
	}
	if hasError {
		t.Fatalf("probe parse stopped early but also carries error nodes; the stopped-early flag would not be the only error signal")
	}

	failed, err := hasParseErrorWith(parser, src)
	if err != nil {
		t.Fatalf("hasParseErrorWith: %v", err)
	}
	if !failed {
		t.Fatalf("stopped-early parse reported as clean")
	}
}
