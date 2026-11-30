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

func TestCountParseErrorsCountsOnlyErrorFiles(t *testing.T) {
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
	got, err := countParseErrors(root, append(append([]string{}, goods...), bad), spec)
	if err != nil {
		t.Fatalf("countParseErrors: %v", err)
	}
	if got != 1 {
		t.Fatalf("countParseErrors = %d, want 1", got)
	}
}

// TestLanguageSpecsMirrorChunkers locks the extension sets and grammar mapping
// to the repo's tree-sitter chunkers. The extension expectations are derived
// from each chunker's SupportedExtensions(), so a chunker that gains or drops
// an extension without this tool following it fails here loudly instead of
// silently skewing the measurement against a corpus the index would never
// parse. The grammars stay pinned: which grammar parses which extension is the
// tool's own mapping, and a wrong pick there changes the ERROR rate it
// measures.
func TestLanguageSpecsMirrorChunkers(t *testing.T) {
	byName := make(map[string]languageSpec, len(languages))
	for _, l := range languages {
		byName[l.name] = l
	}

	// The expectation for each language is the chunker's own answer, not a
	// copy of it typed into this file: adding an extension to a chunker without
	// updating the tool must turn this test red.
	cases := []struct {
		name        string
		chunkerExts func() []string
	}{
		{"python", treesitter.NewPythonChunker().SupportedExtensions},
		{"typescript", treesitter.NewTypeScriptChunker().SupportedExtensions},
		{"javascript", treesitter.NewJSChunker().SupportedExtensions},
		{"rust", treesitter.NewRustChunker().SupportedExtensions},
	}
	for _, c := range cases {
		spec, ok := byName[c.name]
		if !ok {
			t.Fatalf("language %q missing from languages", c.name)
		}
		// Compare as sorted sets: the extension lists are registry keys, not
		// ordered data, so a reordering in either place is not a divergence.
		got, want := sortedExts(spec.exts), sortedExts(c.chunkerExts())
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s extensions = %v, want the chunker's %v", c.name, spec.exts, c.chunkerExts())
		}
	}

	assertGrammar := func(spec languageSpec, ext string, want *gotreesitter.Language) {
		t.Helper()
		if got := spec.grammarFor(ext); got != want {
			t.Errorf("%s: grammarFor(%q) is not the expected grammar", spec.name, ext)
		}
	}

	py := byName["python"]
	assertGrammar(py, "py", grammars.PythonLanguage())
	assertGrammar(py, "pyw", grammars.PythonLanguage())
	assertGrammar(py, "pyi", grammars.PythonLanguage())

	ts := byName["typescript"]
	assertGrammar(ts, "tsx", grammars.TsxLanguage())
	assertGrammar(ts, "ts", grammars.TypescriptLanguage())
	assertGrammar(ts, "mts", grammars.TypescriptLanguage())
	assertGrammar(ts, "cts", grammars.TypescriptLanguage())

	js := byName["javascript"]
	assertGrammar(js, "js", grammars.JavascriptLanguage())
	assertGrammar(js, "mjs", grammars.JavascriptLanguage())

	rs := byName["rust"]
	assertGrammar(rs, "rs", grammars.RustLanguage())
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
	printTable(&buf, rows, "v0.13.4")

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
// reach the stoppedEarly half: a parser told to time out after 1 microsecond on
// an oversized input stops before accepting it, and that tree must be reported
// as an error, not a clean parse.
func TestHasParseErrorWithFlagsStoppedEarlyParse(t *testing.T) {
	var src strings.Builder
	src.WriteString("x = [\n")
	for i := 0; i < 20000; i++ {
		src.WriteString("1,\n")
	}
	src.WriteString("]\n")

	parser := gotreesitter.NewParser(grammars.PythonLanguage())
	parser.SetTimeoutMicros(1)

	// Prove the input really produces a stopped-early tree on this host before
	// asserting the decision, so a timeout that stopped being effective can't
	// silently turn this into a HasError-only test.
	probe, err := parser.Parse([]byte(src.String()))
	if err != nil {
		t.Fatalf("probe parse: %v", err)
	}
	stopped := probe.ParseStoppedEarly()
	probe.Release()
	if !stopped {
		t.Fatalf("probe parse did not stop early; the 1-microsecond timeout is not effective on this host")
	}

	failed, err := hasParseErrorWith(parser, []byte(src.String()))
	if err != nil {
		t.Fatalf("hasParseErrorWith: %v", err)
	}
	if !failed {
		t.Fatalf("stopped-early parse reported as clean")
	}
}
