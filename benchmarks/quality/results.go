package quality

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
)

// ResultsFile is the quality baseline, relative to the benchmarks directory.
// ReportFile is the report rendered from it, written beside it.
const (
	ResultsFile = "results-quality.json"
	ReportFile  = "results-quality.md"
)

// RegressionTolerance is how many points, on the 0-100 scale, hybrid
// recall@10 or nDCG@10 may fall below the baseline before CheckBaseline fails.
const RegressionTolerance = 2.0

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

// removeAll removes a scratch directory, a variable so a test can make the
// removal fail.
var removeAll = os.RemoveAll

// withCorpus checks cfg's commit out at cfg.CorpusDir and runs fn on it with a
// scratch directory, removing both afterwards.
func withCorpus(ctx context.Context, cfg BenchConfig, fn func(root, tmp string) error) (err error) {
	tmp, err := os.MkdirTemp("", "quality-bench-")
	if err != nil {
		return err
	}
	defer func() {
		if rmErr := removeAll(tmp); err == nil && rmErr != nil {
			err = fmt.Errorf("remove scratch directory: %w", rmErr)
		}
	}()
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

// queries is the query count of the first mode in AllModes that ran, so the
// header a run prints does not depend on map order. Every mode scores the same
// rows, so the counts only differ in a hand-built or damaged Results.
func (r *Results) queries() int {
	for _, mode := range AllModes {
		if report, ok := r.Modes[mode]; ok {
			return report.Overall.Queries
		}
	}
	return 0
}

// WriteSummary prints one row of scores, 0 to 100, for each mode that ran,
// and names each mode that did not with what would make it run.
func WriteSummary(w io.Writer, r *Results) error {
	queries := r.queries()
	if _, err := fmt.Fprintf(w, "model %s (%d dimensions), corpus %s, %d queries\n\n", r.Model, r.Dimensions, r.CorpusCommit, queries); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	// Only the first failed write is kept: once one fails the table is lost.
	var err error
	printf := func(format string, args ...any) {
		if err == nil {
			_, err = fmt.Fprintf(tw, format, args...)
		}
	}
	printf("mode\trecall@5\trecall@10\tMRR\tnDCG@10\tunlabelled\n")
	for _, mode := range AllModes {
		report, ok := r.Modes[mode]
		if !ok {
			if mode == ModeHybridRerank {
				printf("%s\tskipped: set LLM_SEMANTIC_RERANKER_API_URL to run it\n", mode)
			} else {
				printf("%s\tdid not run\n", mode)
			}
			continue
		}
		m := report.Overall
		printf("%s\t%.1f\t%.1f\t%.1f\t%.1f\t%d\n", mode, 100*m.Recall5, 100*m.Recall10, 100*m.MRR, 100*m.NDCG10, report.Unlabelled)
	}
	if err != nil {
		return err
	}
	return tw.Flush()
}

// WriteResults writes r as indented JSON to path and the report rendered from
// it to ReportFile in the same directory. It writes neither when r has nothing
// to render.
func WriteResults(path string, r *Results) error {
	report, err := RenderReport(r)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(filepath.Dir(path), ReportFile), []byte(report), 0o644)
}

// LoadResults reads a baseline written by WriteResults. A file that records
// no mode is an error, not a baseline with nothing to hold.
func LoadResults(path string) (*Results, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var r Results
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(r.Modes) == 0 {
		return nil, fmt.Errorf("%s records no mode", path)
	}
	return &r, nil
}

// CheckBaseline compares current against baseline on hybrid recall@10 and
// nDCG@10 and fails when either is more than RegressionTolerance points
// lower. A run against another model, corpus or query set, or one missing
// hybrid on either side, is an error: its numbers do not compare.
func CheckBaseline(baseline, current *Results) error {
	const rebaseline = "if the change is intended, rebaseline with `make bench-quality-write`"
	if baseline.Model != current.Model || baseline.Dimensions != current.Dimensions {
		return fmt.Errorf("baseline is for %s/%d, this run is %s/%d; %s", baseline.Model, baseline.Dimensions, current.Model, current.Dimensions, rebaseline)
	}
	if baseline.CorpusCommit != current.CorpusCommit {
		return fmt.Errorf("baseline is for corpus %s, this run is %s; %s", baseline.CorpusCommit, current.CorpusCommit, rebaseline)
	}
	base, ok := baseline.Modes[ModeHybrid]
	if !ok {
		return fmt.Errorf("baseline records no %s mode; %s", ModeHybrid, rebaseline)
	}
	run, ok := current.Modes[ModeHybrid]
	if !ok {
		return fmt.Errorf("this run has no %s mode", ModeHybrid)
	}
	if base.Overall.Queries != run.Overall.Queries {
		return fmt.Errorf("baseline scored %d queries, this run %d; %s", base.Overall.Queries, run.Overall.Queries, rebaseline)
	}
	var drops []string
	for _, m := range []struct {
		name      string
		base, run float64
	}{
		{"recall@10", base.Overall.Recall10, run.Overall.Recall10},
		{"nDCG@10", base.Overall.NDCG10, run.Overall.NDCG10},
	} {
		if drop := 100 * (m.base - m.run); drop > RegressionTolerance {
			drops = append(drops, fmt.Sprintf("%s %.1f, baseline %.1f (%.1f points down)", m.name, 100*m.run, 100*m.base, drop))
		}
	}
	if len(drops) > 0 {
		return fmt.Errorf("%s search quality fell more than %.1f points: %s; %s", ModeHybrid, RegressionTolerance, strings.Join(drops, "; "), rebaseline)
	}
	return nil
}

// RenderReport formats results-quality.md from r. Every figure in it comes
// from r, on the 0-100 scale the summary prints.
func RenderReport(r *Results) (string, error) {
	if len(r.Modes) == 0 {
		return "", fmt.Errorf("results record no mode")
	}
	queries := r.queries()
	var b strings.Builder
	b.WriteString("# Search quality\n\n")
	b.WriteString("<!-- Generated from results-quality.json by `make bench-quality-write`; do not edit. -->\n\n")
	fmt.Fprintf(&b, "- **Embeddings:** `%s`, %d dimensions, replayed offline from the committed cache\n", r.Model, r.Dimensions)
	fmt.Fprintf(&b, "- **Corpus:** this repository at `%s`\n", r.CorpusCommit)
	fmt.Fprintf(&b, "- **Queries:** %d queries\n", queries)
	fmt.Fprintf(&b, "- **Lexical:** `%s` searches each query as one quoted phrase, so it finds only chunks that contain the whole query verbatim\n", ModeLexical)
	fmt.Fprintf(&b, "- **Gate:** CI fails when %s recall@10 or nDCG@10 falls more than %.1f points below this baseline\n\n", ModeHybrid, RegressionTolerance)
	b.WriteString("| Mode | Recall@5 | Recall@10 | MRR | nDCG@10 | Unlabelled |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|\n")
	for _, mode := range AllModes {
		report, ok := r.Modes[mode]
		if !ok {
			if mode == ModeHybridRerank {
				fmt.Fprintf(&b, "| %s | not recorded: set LLM_SEMANTIC_RERANKER_API_URL |  |  |  |  |\n", mode)
			} else {
				fmt.Fprintf(&b, "| %s | not recorded |  |  |  |  |\n", mode)
			}
			continue
		}
		m := report.Overall
		fmt.Fprintf(&b, "| %s | %.1f | %.1f | %.1f | %.1f | %d |\n", mode, 100*m.Recall5, 100*m.Recall10, 100*m.MRR, 100*m.NDCG10, report.Unlabelled)
	}
	b.WriteString("\n## By query kind\n\n")
	b.WriteString("| Mode | Kind | Queries | Recall@5 | Recall@10 | MRR | nDCG@10 |\n")
	b.WriteString("|---|---|---:|---:|---:|---:|---:|\n")
	for _, mode := range AllModes {
		report, ok := r.Modes[mode]
		if !ok {
			continue
		}
		kinds := make([]string, 0, len(report.ByKind))
		for kind := range report.ByKind {
			kinds = append(kinds, kind)
		}
		sort.Strings(kinds)
		for _, kind := range kinds {
			m := report.ByKind[kind]
			fmt.Fprintf(&b, "| %s | %s | %d | %.1f | %.1f | %.1f | %.1f |\n", mode, kind, m.Queries, 100*m.Recall5, 100*m.Recall10, 100*m.MRR, 100*m.NDCG10)
		}
	}
	fmt.Fprintf(&b, "\nEvery row's scores and unlabelled hits are in [%s](%s). Scored by [`cmd/quality`](cmd/quality/main.go).\n", ResultsFile, ResultsFile)
	return b.String(), nil
}
