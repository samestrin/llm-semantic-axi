// Command chunk-audit prints everything the tree-sitter chunkers make of a
// source file, so the same files can be compared across two gotreesitter
// releases line by line.
//
// For each file it prints the gotreesitter version the binary was built
// against, the numbered source, the parse tree (its S-expression, whether it
// has an error, and whether the parser stopped early), the raw chunker's
// chunks and error, the fallback wrapper's chunks and reason, and which chunks
// cover each source line. A non-blank line no chunk covers is marked
// UNCOVERED: that is source the index would silently lose. A PHP open tag
// alone is marked open-tag instead, because the fallback drops it on purpose.
// Every chunk is printed in full (ID, type, name, lines, signature and
// content), so a changed ID can be traced to the field that changed it.
//
//	chunk-audit -dir benchmarks/cmd/chunk-audit/testdata/ledger p.py ...
//
// Chunk paths, and so chunk IDs, are the arguments exactly as given; -dir only
// says where to read them from. Build one binary per gotreesitter version with
// separate -modfile copies and diff their outputs. It is an audit tool, not
// part of the shipped binaries, and is offline: the grammars are embedded.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic/treesitter"
)

const gotreesitterModulePath = "github.com/odvcencio/gotreesitter"

// grammarFor maps each extension the tree-sitter registry hands out to the
// grammar its chunker parses it with, for printing the tree. It mirrors the
// chunkers the same way benchmarks/cmd/parse-errors does; TestGrammarForCoversEveryChunker
// fails if a registered extension is missing.
var grammarFor = map[string]func() *gotreesitter.Language{
	"py": grammars.PythonLanguage, "pyw": grammars.PythonLanguage, "pyi": grammars.PythonLanguage,
	"ts": grammars.TypescriptLanguage, "mts": grammars.TypescriptLanguage, "cts": grammars.TypescriptLanguage,
	"tsx": grammars.TsxLanguage,
	"js":  grammars.JavascriptLanguage, "jsx": grammars.JavascriptLanguage, "mjs": grammars.JavascriptLanguage, "cjs": grammars.JavascriptLanguage,
	"rs":   grammars.RustLanguage,
	"java": grammars.JavaLanguage,
	"cs":   grammars.CSharpLanguage,
	"kt":   grammars.KotlinLanguage, "kts": grammars.KotlinLanguage,
	"php": grammars.PhpLanguage, "phtml": grammars.PhpLanguage, "php5": grammars.PhpLanguage, "php7": grammars.PhpLanguage,
	"rb":  grammars.RubyLanguage,
	"c":   grammars.CLanguage,
	"cpp": grammars.CppLanguage, "cxx": grammars.CppLanguage, "cc": grammars.CppLanguage, "hpp": grammars.CppLanguage,
	"hxx": grammars.CppLanguage, "hh": grammars.CppLanguage, "h": grammars.CppLanguage,
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run audits each file argument and returns the process exit code. Any file it
// cannot read or route to a chunker is an error, never an empty audit.
func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chunk-audit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "directory the file arguments are read from")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(stderr, "chunk-audit: no files given")
		return 2
	}

	factory := semantic.NewChunkerFactory()
	treesitter.RegisterAll(factory)

	fmt.Fprintf(stdout, "gotreesitter %s\n", gotreesitterVersion())
	for _, path := range fs.Args() {
		content, err := os.ReadFile(filepath.Join(*dir, path))
		if err != nil {
			fmt.Fprintf(stderr, "chunk-audit: %v\n", err)
			return 1
		}
		if err := audit(stdout, factory, path, content); err != nil {
			fmt.Fprintf(stderr, "chunk-audit: %s: %v\n", path, err)
			return 1
		}
	}
	return 0
}

// audit writes the full report for one file.
func audit(w io.Writer, factory *semantic.ChunkerFactory, path string, content []byte) error {
	ext := strings.TrimPrefix(filepath.Ext(path), ".")
	c, ok := factory.GetChunker(ext)
	if !ok {
		return fmt.Errorf("no tree-sitter chunker for extension %q", ext)
	}
	fc, ok := c.(semantic.FallbackChunker)
	if !ok {
		return fmt.Errorf("chunker for %q is %T, not wrapped in the fallback", ext, c)
	}
	lang, ok := grammarFor[ext]
	if !ok {
		return fmt.Errorf("no grammar known for extension %q", ext)
	}

	fmt.Fprintf(w, "\n==== %s\n", path)
	fmt.Fprintln(w, "-- source")
	lines := strings.Split(string(content), "\n")
	for i, l := range lines {
		fmt.Fprintf(w, "%4d| %s\n", i+1, l)
	}

	fmt.Fprintln(w, "-- tree")
	tree, err := treesitter.ParseSource(content, lang())
	if err != nil {
		fmt.Fprintf(w, "parse error: %v\n", err)
	} else {
		root := tree.RootNode()
		fmt.Fprintf(w, "has_error=%t stopped_early=%t\n%s\n", root.HasError(), tree.ParseStoppedEarly(), root.SExpr(lang()))
		tree.Release()
	}

	inner := c
	if u, ok := c.(interface{ Unwrap() semantic.Chunker }); ok {
		inner = u.Unwrap()
	}
	chunks, err := inner.Chunk(path, content)
	fmt.Fprintf(w, "-- chunker (%T)\nerr=%v parse_tree_error=%t\n", inner, err, errors.Is(err, treesitter.ErrParseTree))
	writeChunks(w, chunks)

	chunks, reason, err := fc.ChunkWithFallback(path, content)
	fmt.Fprintf(w, "-- fallback\nreason=%q err=%v\n", reason, err)
	writeChunks(w, chunks)

	fmt.Fprintln(w, "-- coverage (fallback chunks)")
	writeCoverage(w, path, lines, chunks)

	fmt.Fprintln(w, "-- refs (fallback chunks)")
	re, ok := c.(semantic.RefExtractor)
	if !ok {
		fmt.Fprintln(w, "not a ref extractor")
		return nil
	}
	refs, err := re.ExtractRefs(path, content, chunks)
	fmt.Fprintf(w, "err=%v refs=%d\n", err, len(refs))
	for _, r := range refs {
		fmt.Fprintf(w, "%s %s %q target=%q\n", r.ChunkID, r.RefType, r.RefName, r.RefTargetID)
	}
	return nil
}

// writeChunks prints every field of every chunk that a stored chunk is
// identified or found by.
func writeChunks(w io.Writer, chunks []semantic.Chunk) {
	fmt.Fprintf(w, "chunks=%d\n", len(chunks))
	for i, c := range chunks {
		fmt.Fprintf(w, "[%d] id=%s type=%s name=%q lines=%d-%d signature=%q\n", i, c.ID, c.Type, c.Name, c.StartLine, c.EndLine, c.Signature)
		for _, l := range strings.Split(c.Content, "\n") {
			fmt.Fprintf(w, "      | %s\n", l)
		}
	}
}

// writeCoverage prints, for each source line, the indexes of the chunks whose
// line range holds it, and ends with the non-blank lines none of them hold. In
// a PHP file a `<?php` open tag alone is marked open-tag and not listed: the
// fallback gives it no window on purpose, since it holds no code.
func writeCoverage(w io.Writer, path string, lines []string, chunks []semantic.Chunk) {
	isPHP := slices.Contains(treesitter.NewPHPChunker().SupportedExtensions(), strings.TrimPrefix(filepath.Ext(path), "."))
	var uncovered []int
	for i, l := range lines {
		n := i + 1
		var by []string
		for j, c := range chunks {
			if c.StartLine <= n && n <= c.EndLine {
				by = append(by, fmt.Sprint(j))
			}
		}
		mark := strings.Join(by, ",")
		switch {
		case len(by) > 0:
		case strings.TrimSpace(l) == "":
			mark = "blank"
		case isPHP && strings.EqualFold(strings.TrimSpace(l), "<?php"):
			mark = "open-tag"
		default:
			mark = "UNCOVERED"
			uncovered = append(uncovered, n)
		}
		fmt.Fprintf(w, "%4d %-9s| %s\n", n, mark, l)
	}
	fmt.Fprintf(w, "uncovered_nonblank_lines=%v\n", uncovered)
}

// readBuildInfo is debug.ReadBuildInfo, a variable so a test can stand in a
// build with no info, a replaced module, or no gotreesitter at all.
var readBuildInfo = debug.ReadBuildInfo

// gotreesitterVersion reports the exact gotreesitter module version this binary
// was built against.
func gotreesitterVersion() string {
	info, ok := readBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, dep := range info.Deps {
		if dep.Path == gotreesitterModulePath {
			if dep.Replace != nil {
				return dep.Replace.Version
			}
			return dep.Version
		}
	}
	return "unknown"
}
