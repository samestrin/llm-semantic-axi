// Command parse-errors measures how many files in a language corpus a
// tree-sitter parser fails to parse, so a given gotreesitter release's false
// ERROR rate can be compared against the pinned one.
//
// It takes one corpus root per language, selects the files whose extension that
// language's tree-sitter chunker registers, slash-normalises their paths
// relative to the root, sorts those paths bytewise, takes the first N, and
// prints a table of the root, the exact gotreesitter version the binary was
// built against, the SHA-256 of the selected file list, and the number of files
// whose parse produced a tree the repo would report as ErrParseTree. With
// -files it then lists, per language, the root-relative paths of those errored
// files in selection order; without it the output is the table alone.
//
//	parse-errors \
//	  -python    /usr/lib/python3.13 \
//	  -typescript /usr/local/lib/node_modules \
//	  -javascript /usr/local/lib/node_modules \
//	  -rust      ripgrep \
//	  -java      commons-lang \
//	  -csharp    roslyn \
//	  -kotlin    kotlin \
//	  -php       composer \
//	  -ruby      rails \
//	  -c         curl \
//	  -cpp       json \
//	  -swift     swift-syntax
//
// The Rust root is a local checkout of the repository and commit that
// ../edge-audit/corpora.json pins for Rust:
//
//	git clone https://github.com/BurntSushi/ripgrep ripgrep
//	git -C ripgrep checkout 3e85c6c148fdce38a99ceeb9d2780dc7b03b4a4f
//
// This pin supersedes the cargo registry root
// (~/.cargo/registry/src/index.crates.io-*) used by the Epic 43 and 49
// measurements for all future Rust measurements: that directory gains files
// as crates are fetched, so the same flag could select a different file list
// from one run to the next. Those earlier results stand as recorded, but are
// not comparable with counts taken over this checkout.
//
// The Swift root is a local checkout of swift-syntax at tag 604.0.0:
//
//	git clone https://github.com/swiftlang/swift-syntax swift-syntax
//	git -C swift-syntax checkout 050f1a346fbbac0ca2cfb15a95274f7bd1cf0ccf
//
// Swift is measured before the index has a Swift chunker, so that its parse
// rate can decide whether to register one. Until then a Swift count describes
// the grammar only: the index skips .swift files.
//
// It is a measurement tool, not part of the shipped binaries, and is
// deterministic and offline for a fixed corpus: the grammars are embedded and
// no network access is used.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

const (
	gotreesitterModulePath = "github.com/odvcencio/gotreesitter"
	defaultLimit           = 300
)

// languageSpec names a language, the file extensions its tree-sitter chunker
// registers, and how to resolve the grammar for a file of a given extension.
//
// The extension sets and grammar mapping mirror every tree-sitter chunker the
// repo registers under internal/semantic/treesitter: PythonChunker (py, pyw,
// pyi), TypeScriptChunker (ts, tsx, mts, cts) which parses .tsx with the TSX
// grammar and the rest with the TypeScript grammar, JSChunker (js, jsx, mjs,
// cjs), RustChunker (rs), JavaChunker (java), CSharpChunker (cs), KotlinChunker
// (kt, kts), PHPChunker (php, phtml, php5, php7), RubyChunker (rb), CChunker
// (c), and CppChunker (cpp, cxx, cc, hpp, hxx, hh, h). The C++ chunker owns .h,
// so a header is measured with the C++ grammar, as the index parses it. Go is
// not here: its chunker uses the standard library's go/parser, not gotreesitter.
//
// pendingChunker marks the exception: a language measured before its chunker
// exists, whose extensions and grammar mirror nothing yet. Swift is the only
// one. Remove the marker in the change that registers the chunker.
type languageSpec struct {
	name           string
	exts           []string
	grammarFor     func(ext string) *gotreesitter.Language
	pendingChunker bool
}

func constGrammar(lang *gotreesitter.Language) func(string) *gotreesitter.Language {
	return func(string) *gotreesitter.Language { return lang }
}

var languages = []languageSpec{
	{name: "python", exts: []string{"py", "pyw", "pyi"}, grammarFor: constGrammar(grammars.PythonLanguage())},
	{name: "typescript", exts: []string{"ts", "tsx", "mts", "cts"}, grammarFor: func(ext string) *gotreesitter.Language {
		if ext == "tsx" {
			return grammars.TsxLanguage()
		}
		return grammars.TypescriptLanguage()
	}},
	{name: "javascript", exts: []string{"js", "jsx", "mjs", "cjs"}, grammarFor: constGrammar(grammars.JavascriptLanguage())},
	{name: "rust", exts: []string{"rs"}, grammarFor: constGrammar(grammars.RustLanguage())},
	{name: "java", exts: []string{"java"}, grammarFor: constGrammar(grammars.JavaLanguage())},
	{name: "csharp", exts: []string{"cs"}, grammarFor: constGrammar(grammars.CSharpLanguage())},
	{name: "kotlin", exts: []string{"kt", "kts"}, grammarFor: constGrammar(grammars.KotlinLanguage())},
	{name: "php", exts: []string{"php", "phtml", "php5", "php7"}, grammarFor: constGrammar(grammars.PhpLanguage())},
	{name: "ruby", exts: []string{"rb"}, grammarFor: constGrammar(grammars.RubyLanguage())},
	{name: "c", exts: []string{"c"}, grammarFor: constGrammar(grammars.CLanguage())},
	{name: "cpp", exts: []string{"cpp", "cxx", "cc", "hpp", "hxx", "hh", "h"}, grammarFor: constGrammar(grammars.CppLanguage())},
	{name: "swift", exts: []string{"swift"}, grammarFor: constGrammar(grammars.SwiftLanguage()), pendingChunker: true},
}

// row is one line of the emitted table.
type row struct {
	language string
	root     string
	version  string
	hash     string
	errors   int
	errored  []string
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run parses args, measures each requested language corpus, and writes the
// result table to stdout. It returns the process exit code so main stays a
// one-liner and the flag handling, error exits, and table output are testable
// against a real corpus.
func run(args []string, stdout, stderr io.Writer) int {
	roots := make(map[string]*string)
	fs := flag.NewFlagSet("parse-errors", flag.ContinueOnError)
	fs.SetOutput(stderr)
	for i := range languages {
		spec := &languages[i]
		roots[spec.name] = fs.String(spec.name, "", fmt.Sprintf("corpus root for %s (%s)", spec.name, strings.Join(spec.exts, " ")))
	}
	limit := fs.Int("limit", defaultLimit, "number of files to sample per language")
	files := fs.Bool("files", false, "after the table, list each language's errored files (root-relative, in selection order)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	// A failed write to stderr is dropped: each one reports a failure that
	// already gives a nonzero exit, which it cannot change.
	var rows []row
	for i := range languages {
		spec := &languages[i]
		root := *roots[spec.name]
		if strings.TrimSpace(root) == "" {
			continue
		}
		r, err := measure(*spec, root, *limit)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", spec.name, err)
			return 1
		}
		rows = append(rows, r)
	}

	if len(rows) == 0 {
		flags := make([]string, len(languages))
		for i, spec := range languages {
			flags[i] = "-" + spec.name
		}
		_, _ = fmt.Fprintf(stderr, "no language corpus roots given; pass at least one of %s\n", strings.Join(flags, " "))
		return 2
	}

	err := printTable(stdout, rows, gotreesitterVersion())
	if err == nil && *files {
		err = printErroredFiles(stdout, rows)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "parse-errors: %v\n", err)
		return 1
	}
	return 0
}

// measure selects, hashes, and parses one language's corpus.
func measure(spec languageSpec, root string, limit int) (row, error) {
	rel, err := selectFiles(root, spec, limit)
	if err != nil {
		return row{}, err
	}
	if len(rel) == 0 {
		return row{}, fmt.Errorf("no files with extensions %s under %s", strings.Join(spec.exts, ", "), root)
	}
	errored, err := erroredFiles(root, rel, spec)
	if err != nil {
		return row{}, err
	}
	return row{
		language: spec.name,
		root:     root,
		hash:     listHash(rel),
		errors:   len(errored),
		errored:  errored,
	}, nil
}

// selectFiles walks root, keeps regular files whose extension is in spec.exts,
// and returns their slash-normalised paths relative to root, sorted bytewise
// and truncated to limit. Extensions are compared case-sensitively, matching
// the repo's LanguageFromExtension.
func selectFiles(root string, spec languageSpec, limit int) ([]string, error) {
	extSet := make(map[string]bool, len(spec.exts))
	for _, e := range spec.exts {
		extSet[e] = true
	}
	var rel []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !extSet[strings.TrimPrefix(filepath.Ext(p), ".")] {
			return nil
		}
		r, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = append(rel, filepath.ToSlash(r))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(rel)
	if len(rel) > limit {
		rel = rel[:limit]
	}
	return rel, nil
}

// listHash returns the hex SHA-256 of the newline-joined relative paths.
func listHash(paths []string) string {
	sum := sha256.Sum256([]byte(strings.Join(paths, "\n")))
	return hex.EncodeToString(sum[:])
}

// hasParseError reports whether parsing content with lang yields a tree the
// repo's TreeError would flag: the root carries ERROR nodes or the parser
// stopped before the end of input.
func hasParseError(content []byte, lang *gotreesitter.Language) (bool, error) {
	return hasParseErrorWith(gotreesitter.NewParser(lang), content)
}

// hasParseErrorWith parses content with parser and reports the ErrParseTree
// condition. Split from hasParseError so a test can configure a parser that
// stops early and prove that half of the condition is actually reached.
func hasParseErrorWith(parser *gotreesitter.Parser, content []byte) (bool, error) {
	tree, err := parser.Parse(content)
	if err != nil {
		return false, err
	}
	defer tree.Release()
	return treeErrored(tree.RootNode().HasError(), tree.ParseStoppedEarly()), nil
}

// treeErrored reports whether a parse outcome is the repo's ErrParseTree
// condition: the root carries ERROR nodes, or the parser stopped before
// accepting the whole input. It mirrors internal/semantic/treesitter.TreeError
// exactly, so the ERROR count this benchmark prints agrees with the number the
// chunker pipeline would report (callers and refs read that count). Omitting
// the stoppedEarly half would let a parse the parser did not finish be counted
// as clean.
func treeErrored(hasError, stoppedEarly bool) bool {
	return hasError || stoppedEarly
}

// erroredFiles parses each selected file with the grammar the chunker uses for
// its extension and returns the paths that produced an error tree, in the order
// given.
func erroredFiles(root string, paths []string, spec languageSpec) ([]string, error) {
	var errored []string
	for _, rel := range paths {
		ext := strings.TrimPrefix(filepath.Ext(rel), ".")
		content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			return nil, err
		}
		failed, err := hasParseError(content, spec.grammarFor(ext))
		if err != nil {
			return nil, err
		}
		if failed {
			errored = append(errored, rel)
		}
	}
	return errored, nil
}

// gotreesitterVersion returns the exact gotreesitter module version the binary
// was built against, as recorded in the build info. Returns "unknown" when it
// cannot be determined.
func gotreesitterVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, dep := range info.Deps {
		if dep.Path == gotreesitterModulePath {
			return dep.Version
		}
	}
	return "unknown"
}

// printer writes to w and keeps the first write error, so a table the writer
// refused is returned as an error rather than reported as written.
type printer struct {
	w   io.Writer
	err error
}

func (p *printer) printf(format string, args ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, args...)
	}
}

// printTable writes an aligned table to w and returns the first write that
// failed.
func printTable(w io.Writer, rows []row, version string) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	p := &printer{w: tw}
	p.printf("LANGUAGE\tROOT\tGOTREESITTER\tSHA256 (file list)\tERRORS\n")
	for _, r := range rows {
		v := r.version
		if v == "" {
			v = version
		}
		p.printf("%s\t%s\t%s\t%s\t%d\n", r.language, r.root, v, r.hash, r.errors)
	}
	if p.err != nil {
		return p.err
	}
	return tw.Flush()
}

// printErroredFiles writes, after a blank line, one section per row naming its
// errored paths. A language with none says so, so an empty list is not mistaken
// for a language that was not measured. It returns the first write that failed.
func printErroredFiles(w io.Writer, rows []row) error {
	p := &printer{w: w}
	p.printf("\n")
	for _, r := range rows {
		if len(r.errored) == 0 {
			p.printf("%s errored files (0): none\n", r.language)
			continue
		}
		p.printf("%s errored files (%d):\n", r.language, len(r.errored))
		for _, path := range r.errored {
			p.printf("  %s\n", path)
		}
	}
	return p.err
}
