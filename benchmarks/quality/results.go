package quality

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"text/tabwriter"
)

// ResultsFile is the quality baseline, relative to the benchmarks directory.
const ResultsFile = "results-quality.json"

// AllModes is every mode in the order the summary prints them.
var AllModes = []Mode{ModeDense, ModeLexical, ModeHybrid, ModeHybridRerank}

// Results is one benchmark run: the cache's model and the corpus commit it
// was scored against, and a report for each mode that ran. A mode that did not
// run is absent, never a zero report.
type Results struct {
	Model        string           `json:"model"`
	Dimensions   int              `json:"dimensions"`
	CorpusCommit string           `json:"corpus_commit"`
	Modes        map[Mode]*Report `json:"modes"`
}

// BenchConfig names the corpus repository and commit, where to check it out,
// and the offline inputs. CorpusDir must be the directory the cache was
// generated from (normally benchmarks.CheckoutDir): the indexer embeds each
// chunk's absolute path, so a checkout anywhere else misses every cache key.
type BenchConfig struct {
	Repo, Commit, CorpusDir string
	CachePath, QueriesPath  string
}

// withCorpus checks cfg's commit out at cfg.CorpusDir and runs fn on it with a
// scratch directory, removing both afterwards.
func withCorpus(ctx context.Context, cfg BenchConfig, fn func(root, tmp string) error) (err error) {
	tmp, err := os.MkdirTemp("", "quality-bench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	root := cfg.CorpusDir
	remove, err := Checkout(ctx, cfg.Repo, cfg.Commit, root)
	if err != nil {
		return err
	}
	defer func() {
		if rmErr := remove(); err == nil && rmErr != nil {
			err = fmt.Errorf("remove corpus checkout: %w", rmErr)
		}
	}()
	return fn(root, tmp)
}

// Bench checks the corpus out and scores every mode RunModes runs, offline
// from the cache.
func Bench(ctx context.Context, cfg BenchConfig) (*Results, error) {
	cache, err := LoadCache(cfg.CachePath)
	if err != nil {
		return nil, fmt.Errorf("load embedding cache %s: %w", cfg.CachePath, err)
	}
	var reports map[Mode]*Report
	err = withCorpus(ctx, cfg, func(root, tmp string) error {
		var err error
		reports, err = RunModes(ctx, RunConfig{
			CorpusRoot:  root,
			DBPath:      filepath.Join(tmp, "quality.db"),
			CachePath:   cfg.CachePath,
			QueriesPath: cfg.QueriesPath,
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	return &Results{Model: cache.Model, Dimensions: cache.Dimensions, CorpusCommit: cfg.Commit, Modes: reports}, nil
}

// Regenerate checks the corpus out, rebuilds the cache through apiURL, and
// returns the cache as read back from disk, so a caller reports what was
// written rather than what was asked for.
func Regenerate(ctx context.Context, cfg BenchConfig, apiURL, model string) (*Cache, error) {
	err := withCorpus(ctx, cfg, func(root, _ string) error {
		return GenerateCache(ctx, root, cfg.CachePath, cfg.QueriesPath, apiURL, model)
	})
	if err != nil {
		return nil, err
	}
	return LoadCache(cfg.CachePath)
}

// WriteSummary prints one row of scores, 0 to 100, for each mode that ran,
// and names each mode that did not with what would make it run.
func WriteSummary(w io.Writer, r *Results) error {
	queries := 0
	for _, report := range r.Modes {
		queries = report.Overall.Queries
		break
	}
	fmt.Fprintf(w, "model %s (%d dimensions), corpus %s, %d queries\n\n", r.Model, r.Dimensions, r.CorpusCommit, queries)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "mode\trecall@5\trecall@10\tMRR\tnDCG@10\tunlabelled")
	for _, mode := range AllModes {
		report, ok := r.Modes[mode]
		if !ok {
			if mode == ModeHybridRerank {
				fmt.Fprintf(tw, "%s\tskipped: set LLM_SEMANTIC_RERANKER_API_URL to run it\n", mode)
			} else {
				fmt.Fprintf(tw, "%s\tdid not run\n", mode)
			}
			continue
		}
		m := report.Overall
		fmt.Fprintf(tw, "%s\t%.1f\t%.1f\t%.1f\t%.1f\t%d\n", mode, 100*m.Recall5, 100*m.Recall10, 100*m.MRR, 100*m.NDCG10, report.Unlabelled)
	}
	return tw.Flush()
}

// WriteResults writes r as indented JSON to path.
func WriteResults(path string, r *Results) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}
