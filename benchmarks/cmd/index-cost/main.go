//go:build linux

// Command index-cost compares what two llm-semantic builds cost to index the
// same files: median wall time and peak RSS, beside the file, chunk and
// fallback counts each build reported, so a changed denominator shows.
//
//	index-cost -old old/llm-semantic -new new/llm-semantic -out "$SCRATCH" \
//	  -go . -python requests -rust ripgrep ... \
//	  -exclude csharp:path/to/File.cs
//
// Per language it selects the bytewise-first -limit files with the
// parse-errors rule, copies them to a scratch corpus, and runs each build's
// full index -warmup times untimed and -runs times measured, every run into
// an emptied SQLite index directory of that build's own, embedding through a
// loopback fake. It writes index-cost.json and index-cost.md to -out and never
// touches the published results-performance.*. Any failed run, missing
// resource usage, or file count that differs between the builds fails the
// whole comparison and writes nothing.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/samestrin/llm-semantic-axi/v2/benchmarks"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("index-cost", flag.ContinueOnError)
	fs.SetOutput(stderr)
	oldCLI := fs.String("old", "", "the old llm-semantic binary")
	newCLI := fs.String("new", "", "the new llm-semantic binary")
	out := fs.String("out", "", "scratch directory for index-cost.json and index-cost.md")
	warmup := fs.Int("warmup", 1, "untimed index runs per version and language")
	runs := fs.Int("runs", 3, "measured index runs per version and language")
	limit := fs.Int("limit", 300, "files selected per language")
	latency := fs.Duration("latency", 0, "the fake embedder's wait per request")
	var excludes multiFlag
	fs.Var(&excludes, "exclude", "language:path of a selected file neither build indexes (repeatable; recorded in the results)")
	langs := make([]string, 0, len(benchmarks.IndexCostExtensions))
	for l := range benchmarks.IndexCostExtensions {
		langs = append(langs, l)
	}
	sort.Strings(langs)
	roots := map[string]*string{}
	for _, l := range langs {
		roots[l] = fs.String(l, "", fmt.Sprintf("corpus root for %s (%s)", l, strings.Join(benchmarks.IndexCostExtensions[l], " ")))
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// A failed write to stderr is dropped: each one reports a failure that
	// already gives a nonzero exit, or is a progress line. The results go to
	// the files under -out, whose writes RunIndexCost checks.
	if *oldCLI == "" || *newCLI == "" || *out == "" {
		_, _ = fmt.Fprintln(stderr, "index-cost: -old, -new and -out are required")
		return 2
	}
	byLang := map[string][]string{}
	for _, e := range excludes {
		lang, path, ok := strings.Cut(e, ":")
		if !ok || path == "" || roots[lang] == nil || strings.TrimSpace(*roots[lang]) == "" {
			_, _ = fmt.Fprintf(stderr, "index-cost: -exclude %q must be language:path for a language given a corpus root\n", e)
			return 2
		}
		byLang[lang] = append(byLang[lang], path)
	}
	var corpora []benchmarks.IndexCostCorpus
	for _, l := range langs {
		if root := strings.TrimSpace(*roots[l]); root != "" {
			corpora = append(corpora, benchmarks.IndexCostCorpus{Language: l, Root: root, Exclude: byLang[l]})
		}
	}
	if len(corpora) == 0 {
		_, _ = fmt.Fprintf(stderr, "index-cost: no corpus roots given; pass at least one of -%s\n", strings.Join(langs, " -"))
		return 2
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		_, _ = fmt.Fprintln(stderr, "index-cost:", err)
		return 1
	}
	err := benchmarks.RunIndexCost(context.Background(), benchmarks.IndexCostConfig{
		OldCLI: *oldCLI, NewCLI: *newCLI, OutDir: *out, Corpora: corpora,
		Limit: *limit, Warmup: *warmup, Runs: *runs, Latency: *latency,
		Now: time.Now, Machine: benchmarks.ReadMachine,
		Log: func(s string) { _, _ = fmt.Fprintln(stderr, s) },
	}, stdout)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "index-cost:", err)
		return 1
	}
	return 0
}

// multiFlag collects a repeated string flag.
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }
