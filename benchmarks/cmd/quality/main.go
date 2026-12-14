// Command quality scores search quality over the labelled query set and the
// pinned corpus, embedding from the committed cache through a loopback replay
// server, so it needs git and go and no network.
//
//	go run ./benchmarks/cmd/quality             # print each mode's scores
//	go run ./benchmarks/cmd/quality -write      # and rewrite results-quality.json and .md
//	go run ./benchmarks/cmd/quality -generate   # rebuild the cache from LLM_SEMANTIC_API_URL
//
// The hybrid + reranker mode runs only when LLM_SEMANTIC_RERANKER_API_URL is
// set, and that mode does use the network.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/samestrin/llm-semantic-axi/v2/benchmarks"
	"github.com/samestrin/llm-semantic-axi/v2/benchmarks/quality"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("quality", flag.ContinueOnError)
	flags.SetOutput(stderr)
	repo := flags.String("repo", ".", "repository to check the corpus commit out from")
	commit := flags.String("commit", quality.CorpusCommit, "corpus commit the labels are written against")
	corpusDir := flags.String("corpus-dir", benchmarks.CheckoutDir, "where to check the corpus out; the cache only matches the directory it was generated from")
	dir := flags.String("dir", "benchmarks", "benchmark directory")
	write := flags.Bool("write", false, "rewrite the baseline "+quality.ResultsFile)
	generate := flags.Bool("generate", false, "rebuild the embedding cache from a real endpoint instead of scoring")
	apiURL := flags.String("api-url", os.Getenv("LLM_SEMANTIC_API_URL"), "embedding endpoint for -generate")
	model := flags.String("model", quality.CacheModel, "embedding model for -generate")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	cfg := quality.BenchConfig{
		Repo:        *repo,
		Commit:      *commit,
		CorpusDir:   *corpusDir,
		CachePath:   filepath.Join(*dir, "quality", quality.CacheFile),
		QueriesPath: filepath.Join(*dir, "quality", quality.QueriesFile),
	}
	ctx := context.Background()

	// A failed write to stderr is dropped: each one reports a failure that
	// already gives a nonzero exit, or is a progress line. Writes to stdout
	// carry the result and are checked.
	if *generate {
		if *apiURL == "" {
			_, _ = fmt.Fprintln(stderr, "quality: -generate needs an embedding endpoint: set LLM_SEMANTIC_API_URL or pass -api-url")
			return 1
		}
		_, _ = fmt.Fprintf(stderr, "embedding the corpus and queries with %s at %s\n", *model, *apiURL)
		cache, err := quality.Regenerate(ctx, cfg, *apiURL, *model)
		if err == nil {
			_, err = fmt.Fprintf(stdout, "wrote %s: model %s, %d dimensions, %d vectors\n", cfg.CachePath, cache.Model, cache.Dimensions, cache.Len())
		}
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "quality:", err)
			return 1
		}
		return 0
	}

	results, err := quality.Bench(ctx, cfg)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "quality:", err)
		return 1
	}
	if err := quality.WriteSummary(stdout, results); err != nil {
		_, _ = fmt.Fprintln(stderr, "quality:", err)
		return 1
	}
	if *write {
		path := filepath.Join(*dir, quality.ResultsFile)
		err := quality.WriteResults(path, results)
		if err == nil {
			_, err = fmt.Fprintf(stdout, "\nwrote %s and %s\n", path, filepath.Join(*dir, quality.ReportFile))
		}
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "quality:", err)
			return 1
		}
	}
	return 0
}
