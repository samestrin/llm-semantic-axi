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
	// A failed write to stderr is dropped: each one reports a failure that
	// already gives a nonzero exit, which it cannot change.
	if fs.NArg() == 0 {
		_, _ = fmt.Fprintln(stderr, "chunk-audit: no files given")
		return 2
	}

	factory := semantic.NewChunkerFactory()
	treesitter.RegisterAll(factory)

	if _, err := fmt.Fprintf(stdout, "gotreesitter %s\n", gotreesitterVersion()); err != nil {
		_, _ = fmt.Fprintf(stderr, "chunk-audit: %v\n", err)
		return 1
	}
	for _, path := range fs.Args() {
		content, err := os.ReadFile(filepath.Join(*dir, path))
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "chunk-audit: %v\n", err)
			return 1
		}
		if err := audit(stdout, factory, path, content); err != nil {
			_, _ = fmt.Fprintf(stderr, "chunk-audit: %s: %v\n", path, err)
			return 1
		}
	}
	return 0
}

// printer writes a report and keeps the first write error, so a report the
// writer refused ends in an error rather than an audit that looks finished.
type printer struct {
	w   io.Writer
	err error
}

func (p *printer) printf(format string, args ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, args...)
	}
}

// audit writes the full report for one file and returns the first write that
// failed.
func audit(out io.Writer, factory *semantic.ChunkerFactory, path string, content []byte) error {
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

	w := &printer{w: out}
	w.printf("\n==== %s\n", path)
	w.printf("-- source\n")
	lines := strings.Split(string(content), "\n")
	for i, l := range lines {
		w.printf("%4d| %s\n", i+1, l)
	}

	w.printf("-- tree\n")
	tree, err := treesitter.ParseSource(content, lang())
	if err != nil {
		w.printf("parse error: %v\n", err)
	} else {
		root := tree.RootNode()
		w.printf("has_error=%t stopped_early=%t\n%s\n", root.HasError(), tree.ParseStoppedEarly(), root.SExpr(lang()))
		tree.Release()
	}

	inner := c
	if u, ok := c.(interface{ Unwrap() semantic.Chunker }); ok {
		inner = u.Unwrap()
	}
	chunks, err := inner.Chunk(path, content)
	w.printf("-- chunker (%T)\nerr=%v parse_tree_error=%t\n", inner, err, errors.Is(err, treesitter.ErrParseTree))
	writeChunks(w, chunks)

	chunks, reason, err := fc.ChunkWithFallback(path, content)
	w.printf("-- fallback\nreason=%q err=%v\n", reason, err)
	writeChunks(w, chunks)

	w.printf("-- coverage (fallback chunks)\n")
	writeCoverage(w, path, lines, chunks)

	w.printf("-- refs (fallback chunks)\n")
	re, ok := c.(semantic.RefExtractor)
	if !ok {
		w.printf("not a ref extractor\n")
		return w.err
	}
	refs, err := re.ExtractRefs(path, content, chunks)
	w.printf("err=%v refs=%d\n", err, len(refs))
	for _, r := range refs {
		w.printf("%s %s %q target=%q\n", r.ChunkID, r.RefType, r.RefName, r.RefTargetID)
	}
	return w.err
}

// writeChunks prints every field of every chunk that a stored chunk is
// identified or found by.
func writeChunks(w *printer, chunks []semantic.Chunk) {
	w.printf("chunks=%d\n", len(chunks))
	for i, c := range chunks {
		w.printf("[%d] id=%s type=%s name=%q lines=%d-%d signature=%q\n", i, c.ID, c.Type, c.Name, c.StartLine, c.EndLine, c.Signature)
		for _, l := range strings.Split(c.Content, "\n") {
			w.printf("      | %s\n", l)
		}
	}
}

// writeCoverage prints, for each source line, the indexes of the chunks whose
// line range holds it, and ends with the non-blank lines none of them hold. In
// a PHP file a `<?php` open tag alone is marked open-tag and not listed: the
// fallback gives it no window on purpose, since it holds no code.
func writeCoverage(w *printer, path string, lines []string, chunks []semantic.Chunk) {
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
		w.printf("%4d %-9s| %s\n", n, mark, l)
	}
	w.printf("uncovered_nonblank_lines=%v\n", uncovered)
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
