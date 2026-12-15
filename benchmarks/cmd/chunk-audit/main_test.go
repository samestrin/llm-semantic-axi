package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/odvcencio/gotreesitter"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic/treesitter"
)

const ledgerDir = "testdata/ledger"

// ledgerFixtures maps each Epic 49 ledger fixture, by the path its test chunks
// it under, to the test file whose source it copies.
var ledgerFixtures = map[string]string{
	"p.py":          "fallback_test.go",
	"pkg/broken.py": "fallback_test.go",
	"broken.py":     "fallback_test.go",
	"D.cs":          "chunker_csharp_test.go",
	"a.java":        "chunker_java_test.go",
	"B.java":        "chunker_java_test.go",
}

func ledgerPaths() []string {
	var paths []string
	for p := range ledgerFixtures {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

func errParsePaths(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(ledgerDir, "errparse"))
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, e := range entries {
		paths = append(paths, e.Name())
	}
	return paths
}

// Defends the ledger evidence against drift: each fixture must be the exact
// source its test chunks, or the audit describes a file no test runs. A test
// source edited without its fixture fails here.
func TestLedgerFixturesMatchTheTestSources(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", "internal", "semantic", "treesitter", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for path, testFile := range ledgerFixtures {
		b, err := os.ReadFile(filepath.Join(ledgerDir, path))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(read(testFile), strconv.Quote(string(b))) {
			t.Errorf("%s is not a source literal in %s", path, testFile)
		}
	}

	src := read("fallback_test.go")
	for _, name := range errParsePaths(t) {
		b, err := os.ReadFile(filepath.Join(ledgerDir, "errparse", name))
		if err != nil {
			t.Fatal(err)
		}
		ext := strings.TrimPrefix(filepath.Ext(name), ".")
		want := regexp.MustCompile(regexp.QuoteMeta(strconv.Quote(ext)+":") + `\s+` + regexp.QuoteMeta(strconv.Quote(string(b))))
		if !want.MatchString(src) {
			t.Errorf("errparse/%s is not brokenSamples[%q]", name, ext)
		}
	}
}

// Defends the errparse fixtures covering what TestChunkers_ReturnTheirChunksWithErrParseTree
// covers: one per registered extension, so the audit shows every chunker.
func TestErrParseFixturesCoverEveryExtension(t *testing.T) {
	factory := semantic.NewChunkerFactory()
	treesitter.RegisterAll(factory)
	have := map[string]bool{}
	for _, name := range errParsePaths(t) {
		have[strings.TrimPrefix(filepath.Ext(name), ".")] = true
	}
	for _, ext := range factory.SupportedExtensions() {
		if !have[ext] {
			t.Errorf("no errparse fixture for %q", ext)
		}
	}
}

// Defends the tree printout: an extension the registry routes but the audit
// cannot parse would stop the audit for that language.
func TestGrammarForCoversEveryChunker(t *testing.T) {
	factory := semantic.NewChunkerFactory()
	treesitter.RegisterAll(factory)
	exts := factory.SupportedExtensions()
	for _, ext := range exts {
		if _, ok := grammarFor[ext]; !ok {
			t.Errorf("no grammar for registered extension %q", ext)
		}
	}
	if len(grammarFor) != len(exts) {
		t.Errorf("grammarFor has %d extensions, the registry %d", len(grammarFor), len(exts))
	}
}

// Defends the audit's whole report on every ledger fixture, on whichever
// gotreesitter the binary is built with: each section is printed, and the
// fallback leaves no non-blank line of any fixture outside a chunk.
func TestRunAuditsEveryLedgerFixture(t *testing.T) {
	for _, tc := range []struct {
		dir   string
		paths []string
	}{
		{ledgerDir, ledgerPaths()},
		{filepath.Join(ledgerDir, "errparse"), errParsePaths(t)},
	} {
		var out, errOut bytes.Buffer
		code := run(append([]string{"-dir", tc.dir}, tc.paths...), &out, &errOut)
		if code != 0 {
			t.Fatalf("exit %d, stderr: %s", code, errOut.String())
		}
		got := out.String()
		if !strings.HasPrefix(got, "gotreesitter v") {
			t.Errorf("report does not start with the gotreesitter version: %.40q", got)
		}
		for _, p := range tc.paths {
			if !strings.Contains(got, "\n==== "+p+"\n") {
				t.Errorf("no report for %s", p)
			}
		}
		for _, section := range []string{"-- source", "-- tree", "-- chunker", "-- fallback", "-- coverage", "-- refs"} {
			if n := strings.Count(got, section); n != len(tc.paths) {
				t.Errorf("%q printed %d times, want %d", section, n, len(tc.paths))
			}
		}
		if n := strings.Count(got, "uncovered_nonblank_lines=[]\n"); n != len(tc.paths) {
			t.Errorf("%d of %d files have every non-blank line in a chunk:\n%s", n, len(tc.paths), got)
		}
	}
}

// Defends the rule above everything else: a file the audit cannot read or
// route is an error exit, never an empty report.
func TestRunFailsLoudly(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		code int
		want string
	}{
		"no files":      {nil, 2, "no files given"},
		"bad flag":      {[]string{"-nope"}, 2, "flag provided but not defined"},
		"missing file":  {[]string{"-dir", ledgerDir, "absent.py"}, 1, "absent.py"},
		"unrouted file": {[]string{"-dir", ".", "main.go"}, 1, `no tree-sitter chunker for extension "go"`},
	} {
		t.Run(name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if code := run(tc.args, &out, &errOut); code != tc.code {
				t.Errorf("exit %d, want %d", code, tc.code)
			}
			if !strings.Contains(errOut.String(), tc.want) {
				t.Errorf("stderr = %q, want it to contain %q", errOut.String(), tc.want)
			}
		})
	}
}

// Defends the two refusals that only a chunker the real registry never builds
// can reach: an unwrapped chunker, and an extension with no grammar to print.
func TestAuditRejectsChunkersItCannotReport(t *testing.T) {
	plain := semantic.NewGenericChunker(100)
	factory := semantic.NewChunkerFactory()
	factory.Register("zz", plain)
	if err := audit(&bytes.Buffer{}, factory, "a.zz", []byte("x\n")); err == nil || !strings.Contains(err.Error(), "not wrapped") {
		t.Errorf("unwrapped chunker: err = %v", err)
	}

	factory = semantic.NewChunkerFactory()
	factory.Register("zz", treesitter.WithFallback(plain))
	if err := audit(&bytes.Buffer{}, factory, "a.zz", []byte("x\n")); err == nil || !strings.Contains(err.Error(), "no grammar") {
		t.Errorf("no grammar: err = %v", err)
	}
}

// Defends the coverage column: a non-blank line no chunk holds must be marked
// UNCOVERED and listed, a blank one must not, and a line two chunks hold names
// both.
func TestWriteCoverageMarksUncoveredLines(t *testing.T) {
	lines := []string{"def a():", "lost", "   ", "    pass"}
	chunks := []semantic.Chunk{{StartLine: 1, EndLine: 1}, {StartLine: 1, EndLine: 1}, {StartLine: 4, EndLine: 4}}
	var out bytes.Buffer
	writeCoverage(&printer{w: &out}, "a.py", lines, chunks)
	got := out.String()
	for _, want := range []string{
		"   1 0,1      | def a():\n",
		"   2 UNCOVERED| lost\n",
		"   3 blank    |    \n",
		"   4 2        |     pass\n",
		"uncovered_nonblank_lines=[2]\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("coverage missing %q:\n%s", want, got)
		}
	}
}

// Defends the audit against both a false loss and a hidden one: the fallback
// gives a PHP open tag alone no window (Epic 60 T1), so that line is marked
// open-tag and not listed, but only in a PHP file; the same line anywhere else
// is source the index would lose and stays UNCOVERED.
func TestWriteCoverageExemptsOnlyAPHPOpenTag(t *testing.T) {
	lines := []string{"<?php", "", "function f(){}"}
	chunks := []semantic.Chunk{{StartLine: 3, EndLine: 3}}
	for _, path := range []string{"a.php", "a.phtml"} {
		var out bytes.Buffer
		writeCoverage(&printer{w: &out}, path, lines, chunks)
		got := out.String()
		for _, want := range []string{"   1 open-tag | <?php\n", "uncovered_nonblank_lines=[]\n"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: coverage missing %q:\n%s", path, want, got)
			}
		}
	}
	var out bytes.Buffer
	writeCoverage(&printer{w: &out}, "a.py", lines, chunks)
	if got := out.String(); !strings.Contains(got, "   1 UNCOVERED| <?php\n") || !strings.Contains(got, "uncovered_nonblank_lines=[1]\n") {
		t.Errorf("a.py: the `<?php` line must stay UNCOVERED:\n%s", got)
	}
}

// fallbackOnly is a fallback-wrapped chunker that extracts no references: the
// shape a future registry entry could take, which the real one never builds.
type fallbackOnly struct{ semantic.Chunker }

func (f fallbackOnly) ChunkWithFallback(path string, content []byte) ([]semantic.Chunk, semantic.FallbackReason, error) {
	chunks, err := f.Chunk(path, content)
	return chunks, semantic.FallbackNone, err
}

// Defends the two report lines no real chunker reaches: a grammar the parser
// refuses must print the parse error and no tree, rather than a tree that
// looks clean, and a chunker with no ref extraction must say so, rather than
// print refs=0 as though it looked and found none.
func TestAuditReportsParseFailureAndNoRefExtractor(t *testing.T) {
	grammarFor["zz"] = func() *gotreesitter.Language { return &gotreesitter.Language{} }
	t.Cleanup(func() { delete(grammarFor, "zz") })
	factory := semantic.NewChunkerFactory()
	factory.Register("zz", fallbackOnly{semantic.NewGenericChunker(100)})

	var out bytes.Buffer
	if err := audit(&out, factory, "a.zz", []byte("x\n")); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"-- tree\nparse error: ", "-- refs (fallback chunks)\nnot a ref extractor\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("report missing %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"has_error=", "refs="} {
		if strings.Contains(got, unwanted) {
			t.Errorf("report has %q:\n%s", unwanted, got)
		}
	}
}

// Defends the report header naming the gotreesitter the binary really holds:
// a replaced module reports the replacement's version, and a build with no
// info or no gotreesitter says unknown instead of a version it cannot know.
func TestRunHeaderNamesTheGotreesitterVersion(t *testing.T) {
	t.Cleanup(func() { readBuildInfo = debug.ReadBuildInfo })
	dep := func(replace *debug.Module) *debug.BuildInfo {
		return &debug.BuildInfo{Deps: []*debug.Module{
			{Path: "example.com/other", Version: "v9.9.9"},
			{Path: gotreesitterModulePath, Version: "v0.1.0", Replace: replace},
		}}
	}
	for name, tc := range map[string]struct {
		info *debug.BuildInfo
		ok   bool
		want string
	}{
		"required":        {dep(nil), true, "v0.1.0"},
		"replaced":        {dep(&debug.Module{Path: gotreesitterModulePath, Version: "v0.2.0"}), true, "v0.2.0"},
		"no build info":   {nil, false, "unknown"},
		"no gotreesitter": {&debug.BuildInfo{Deps: []*debug.Module{{Path: "example.com/other", Version: "v9.9.9"}}}, true, "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			readBuildInfo = func() (*debug.BuildInfo, bool) { return tc.info, tc.ok }
			var out, errOut bytes.Buffer
			if code := run([]string{"-dir", ledgerDir, "p.py"}, &out, &errOut); code != 0 {
				t.Fatalf("exit %d, stderr: %s", code, errOut.String())
			}
			if want := "gotreesitter " + tc.want + "\n"; !strings.HasPrefix(out.String(), want) {
				t.Errorf("header = %.40q, want %q", out.String(), want)
			}
		})
	}
}
