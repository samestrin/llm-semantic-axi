// Command parse-errors measures how many files in a language corpus a
// tree-sitter parser fails to parse, so a given gotreesitter release's false
// ERROR rate can be compared against the pinned one.
//
// It takes one corpus root per language, selects the files whose extension that
// language's tree-sitter chunker registers, slash-normalises their paths
// relative to the root, sorts those paths bytewise, takes the first N, and
// prints a table of the root, the exact gotreesitter version the binary was
// built against, the SHA-256 of the selected file list, and the number of files
// whose parse produced a tree the repo would report as ErrParseTree.
//
//	parse-errors \
//	  -python    /usr/lib/python3.13 \
//	  -typescript /usr/local/lib/node_modules \
//	  -javascript /usr/local/lib/node_modules \
//	  -rust      /paperclip/.cargo/registry/src/index.crates.io-1949cf8c6b5b557f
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
// The extension sets and grammar mapping mirror the repo's tree-sitter chunkers
// under internal/semantic/treesitter: PythonChunker (py, pyw, pyi),
// RustChunker (rs), JSChunker (js, jsx, mjs, cjs), and TypeScriptChunker
// (ts, tsx, mts, cts) which parses .tsx with the TSX grammar and the rest with
// the TypeScript grammar.
type languageSpec struct {
	name       string
	exts       []string
	grammarFor func(ext string) *gotreesitter.Language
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
}

// row is one line of the emitted table.
type row struct {
	language string
	root     string
	version  string
	hash     string
	errors   int
}

func main() {
	roots := make(map[string]*string)
	fs := flag.NewFlagSet("parse-errors", flag.ExitOnError)
	for i := range languages {
		spec := &languages[i]
		roots[spec.name] = fs.String(spec.name, "", fmt.Sprintf("corpus root for %s (%s)", spec.name, strings.Join(spec.exts, " ")))
	}
	limit := fs.Int("limit", defaultLimit, "number of files to sample per language")
	if err := fs.Parse(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	var rows []row
	for i := range languages {
		spec := &languages[i]
		root := *roots[spec.name]
		if strings.TrimSpace(root) == "" {
			continue
		}
		r, err := measure(*spec, root, *limit)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", spec.name, err)
			os.Exit(1)
		}
		rows = append(rows, r)
	}

	if len(rows) == 0 {
		fmt.Fprintln(os.Stderr, "no language corpus roots given; pass at least one -python/-typescript/-javascript/-rust flag")
		os.Exit(2)
	}

	printTable(rows, gotreesitterVersion())
}

// measure selects, hashes, and parses one language's corpus.
func measure(spec languageSpec, root string, limit int) (row, error) {
	rel, err := selectFiles(root, spec, limit)
	if err != nil {
		return row{}, err
	}
	errs, err := countParseErrors(root, rel, spec)
	if err != nil {
		return row{}, err
	}
	return row{
		language: spec.name,
		root:     root,
		hash:     listHash(rel),
		errors:   errs,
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
	parser := gotreesitter.NewParser(lang)
	tree, err := parser.Parse(content)
	if err != nil {
		return false, err
	}
	defer tree.Release()
	return tree.RootNode().HasError() || tree.ParseStoppedEarly(), nil
}

// countParseErrors parses each selected file with the grammar the chunker uses
// for its extension and returns how many produced an error tree.
func countParseErrors(root string, paths []string, spec languageSpec) (int, error) {
	errs := 0
	for _, rel := range paths {
		ext := strings.TrimPrefix(filepath.Ext(rel), ".")
		content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			return 0, err
		}
		failed, err := hasParseError(content, spec.grammarFor(ext))
		if err != nil {
			return 0, err
		}
		if failed {
			errs++
		}
	}
	return errs, nil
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

// printTable writes an aligned table to os.Stdout.
func printTable(rows []row, version string) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "LANGUAGE\tROOT\tGOTREESITTER\tSHA256 (file list)\tERRORS\n")
	for _, r := range rows {
		v := r.version
		if v == "" {
			v = version
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\n", r.language, r.root, v, r.hash, r.errors)
	}
	w.Flush()
}
