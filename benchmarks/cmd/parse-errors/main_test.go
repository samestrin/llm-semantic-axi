package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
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
// to the repo's tree-sitter chunkers, so a future chunker change that is not
// reflected here fails loudly instead of silently skewing the measurement.
func TestLanguageSpecsMirrorChunkers(t *testing.T) {
	byName := make(map[string]languageSpec, len(languages))
	for _, l := range languages {
		byName[l.name] = l
	}

	cases := []struct {
		name string
		exts []string
	}{
		{"python", []string{"py", "pyw", "pyi"}},
		{"typescript", []string{"ts", "tsx", "mts", "cts"}},
		{"javascript", []string{"js", "jsx", "mjs", "cjs"}},
		{"rust", []string{"rs"}},
	}
	for _, c := range cases {
		spec, ok := byName[c.name]
		if !ok {
			t.Fatalf("language %q missing from languages", c.name)
		}
		if !reflect.DeepEqual(spec.exts, c.exts) {
			t.Errorf("%s extensions = %v, want %v", c.name, spec.exts, c.exts)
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
