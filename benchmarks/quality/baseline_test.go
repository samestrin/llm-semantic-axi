package quality

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/benchmarks"
)

// baselinePath and reportPath are the committed baseline and the report
// generated from it, read from the package directory.
var (
	baselinePath = filepath.Join("..", ResultsFile)
	reportPath   = filepath.Join("..", ReportFile)
)

// committed holds the one scoring run over the committed cache that the
// offline tests share: indexing the pinned corpus under -race takes minutes,
// so two runs of it would put the package near go test's default timeout.
var committed struct {
	once    sync.Once
	results *Results
	err     error
}

// committedRun checks the pinned corpus out at benchmarks.CheckoutDir and
// scores every mode from the committed cache, with a loopback stand-in
// reranker so the reranker mode runs too, refusing any non-loopback request.
// It runs once per test binary and removes the checkout before returning.
func committedRun(t *testing.T) *Results {
	t.Helper()
	committed.once.Do(func() { committed.results, committed.err = scoreCommitted() })
	if committed.err != nil {
		t.Fatal(committed.err)
	}
	return committed.results
}

func scoreCommitted() (_ *Results, err error) {
	original := http.DefaultTransport
	http.DefaultTransport = loopbackOnlyTransport{base: original}
	defer func() { http.DefaultTransport = original }()
	// The fake's write error is returned once the server has closed, so a
	// failed response cannot score as a clean run.
	var (
		writeMu  sync.Mutex
		writeErr error
	)
	defer func() {
		writeMu.Lock()
		defer writeMu.Unlock()
		if err == nil && writeErr != nil {
			err = fmt.Errorf("reranker fake: %w", writeErr)
		}
	}()
	reranker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprint(w, `{"results":[]}`); err != nil {
			writeMu.Lock()
			writeErr = errors.Join(writeErr, err)
			writeMu.Unlock()
		}
	}))
	defer reranker.Close()

	ctx := context.Background()
	cache, err := LoadCache(CacheFile)
	if err != nil {
		return nil, err
	}
	repo, err := RepoRoot(ctx, ".")
	if err != nil {
		return nil, err
	}
	root := benchmarks.CheckoutDir
	remove, err := Checkout(ctx, repo, CorpusCommit, root)
	if err != nil {
		return nil, err
	}
	defer func() {
		if rmErr := remove(); err == nil && rmErr != nil {
			err = fmt.Errorf("remove corpus: %w", rmErr)
		}
	}()
	tmp, err := os.MkdirTemp("", "quality-test-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if rmErr := os.RemoveAll(tmp); err == nil && rmErr != nil {
			err = fmt.Errorf("remove temp dir: %w", rmErr)
		}
	}()
	reports, err := RunModes(ctx, RunConfig{
		CorpusRoot:     root,
		DBPath:         filepath.Join(tmp, "quality.db"),
		CachePath:      CacheFile,
		QueriesPath:    QueriesFile,
		RerankerAPIURL: reranker.URL,
	})
	if err != nil {
		return nil, err
	}
	return &Results{Model: cache.Model, Dimensions: cache.Dimensions, CorpusCommit: CorpusCommit, Modes: reports}, nil
}

// Defends search quality: a change to chunking, fusion, the lexical index or
// the embedder that loses more than RegressionTolerance points of hybrid
// recall@10 or nDCG@10 fails CI instead of shipping unmeasured. It reads the
// baseline and writes nothing; `make bench-quality-write` is the one way to
// move it.
func TestHybridHoldsTheBaseline(t *testing.T) {
	before, err := os.ReadFile(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := LoadResults(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	current := committedRun(t)
	if err := CheckBaseline(baseline, current); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("the gate rewrote %s", baselinePath)
	}
}

// Defends the generated report against a figure typed in by hand: every byte
// of results-quality.md must be what the committed JSON renders to.
func TestReportMatchesTheBaseline(t *testing.T) {
	baseline, err := LoadResults(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	want, err := RenderReport(baseline)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s is out of date with %s; run `make bench-quality-write`.\n--- in file ---\n%s\n--- rendered ---\n%s", reportPath, baselinePath, got, want)
	}
}

// Defends the committed baseline against recording less than the offline
// modes: a baseline with no hybrid row has nothing for the gate to hold.
func TestBaselineRecordsEveryOfflineMode(t *testing.T) {
	baseline, err := LoadResults(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	set, err := LoadQueries(QueriesFile)
	if err != nil {
		t.Fatal(err)
	}
	if baseline.Model != CacheModel || baseline.Dimensions != CacheDimensions || baseline.CorpusCommit != CorpusCommit {
		t.Errorf("baseline header = %s/%d/%s", baseline.Model, baseline.Dimensions, baseline.CorpusCommit)
	}
	for _, mode := range []Mode{ModeDense, ModeLexical, ModeHybrid} {
		report, ok := baseline.Modes[mode]
		if !ok {
			t.Errorf("baseline has no %s mode", mode)
			continue
		}
		if report.Overall.Queries != len(set.Queries) {
			t.Errorf("%s scored %d rows, the query set has %d", mode, report.Overall.Queries, len(set.Queries))
		}
	}
}

// fixtureBaseline is a copy of the committed baseline for a test to plant
// changes in.
func fixtureBaseline(t *testing.T) *Results {
	t.Helper()
	r, err := LoadResults(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Defends the gate in both directions on planted fixtures: a run equal to the
// baseline, or up to RegressionTolerance points below it, passes; one more
// than RegressionTolerance points below on either metric fails and names it.
func TestCheckBaselineTolerance(t *testing.T) {
	cases := []struct {
		name     string
		plant    func(m *Metrics)
		failWith string
	}{
		{"equal", func(*Metrics) {}, ""},
		{"better", func(m *Metrics) { m.Recall10 += 0.05; m.NDCG10 += 0.05 }, ""},
		{"recall@10 1.9 points down", func(m *Metrics) { m.Recall10 -= 0.019 }, ""},
		{"nDCG@10 1.9 points down", func(m *Metrics) { m.NDCG10 -= 0.019 }, ""},
		{"recall@10 2.1 points down", func(m *Metrics) { m.Recall10 -= 0.021 }, "recall@10"},
		{"nDCG@10 2.1 points down", func(m *Metrics) { m.NDCG10 -= 0.021 }, "nDCG@10"},
		{"other metrics far down", func(m *Metrics) { m.Recall5 -= 0.2; m.MRR -= 0.2 }, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseline := fixtureBaseline(t)
			current := fixtureBaseline(t)
			tc.plant(&current.Modes[ModeHybrid].Overall)
			err := CheckBaseline(baseline, current)
			if tc.failWith == "" {
				if err != nil {
					t.Fatalf("CheckBaseline failed: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("CheckBaseline passed a drop of more than the tolerance")
			}
			if !strings.Contains(err.Error(), tc.failWith) || !strings.Contains(err.Error(), "make bench-quality-write") {
				t.Errorf("error does not name %q and the rebaseline command: %v", tc.failWith, err)
			}
		})
	}
}

// Defends the gate against passing a comparison it cannot make: a missing
// hybrid report, or a run against another model, corpus or query set, is an
// error rather than a pass on numbers that mean something else.
func TestCheckBaselineRefusesAnIncomparableRun(t *testing.T) {
	cases := map[string]func(baseline, current *Results){
		"baseline without hybrid": func(b, _ *Results) { delete(b.Modes, ModeHybrid) },
		"run without hybrid":      func(_, c *Results) { delete(c.Modes, ModeHybrid) },
		"other model":             func(_, c *Results) { c.Model = "another-model" },
		"other dimensions":        func(_, c *Results) { c.Dimensions = 384 },
		"other corpus":            func(_, c *Results) { c.CorpusCommit = "0000000" },
		"other query count":       func(_, c *Results) { c.Modes[ModeHybrid].Overall.Queries++ },
	}
	for name, plant := range cases {
		t.Run(name, func(t *testing.T) {
			baseline, current := fixtureBaseline(t), fixtureBaseline(t)
			plant(baseline, current)
			if err := CheckBaseline(baseline, current); err == nil {
				t.Fatal("CheckBaseline passed an incomparable run")
			}
		})
	}
}

// Defends LoadResults against an empty or modeless baseline reading as a
// valid one the gate then has nothing to compare against.
func TestLoadResultsRefusesAnEmptyBaseline(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"empty":    "",
		"no modes": `{"model":"m","dimensions":1,"corpus_commit":"c","modes":{}}`,
	} {
		path := filepath.Join(dir, name+".json")
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadResults(path); err == nil {
			t.Errorf("%s: LoadResults returned no error", name)
		}
	}
}

// Defends LoadResults against a missing baseline reading as no baseline to
// hold: the gate must fail, not pass with nothing to compare.
func TestLoadResultsFailsOnAMissingPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), ResultsFile)
	if r, err := LoadResults(path); err == nil {
		t.Fatalf("LoadResults of a missing file returned %+v and no error", r)
	}
}

// Defends WriteResults against writing a baseline with no mode in it, or a
// report with no baseline under it: results with nothing to render write
// neither file.
func TestWriteResultsWithNoModesWritesNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ResultsFile)
	for name, r := range map[string]*Results{
		"nil modes":   {Model: "m", Dimensions: 4, CorpusCommit: "abc"},
		"empty modes": {Model: "m", Dimensions: 4, CorpusCommit: "abc", Modes: map[Mode]*Report{}},
	} {
		if err := WriteResults(path, r); err == nil {
			t.Errorf("%s: WriteResults returned no error", name)
		}
		for _, file := range []string{path, filepath.Join(dir, ReportFile)} {
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Errorf("%s: %s was written: %v", name, filepath.Base(file), err)
			}
		}
	}
}

// Defends the report renderer: every mode that ran gets its figures on the
// 0-100 scale the summary prints, and a mode that did not run is named as
// skipped rather than left out.
func TestRenderReportNamesEveryMode(t *testing.T) {
	r := &Results{Model: "m", Dimensions: 4, CorpusCommit: "abc", Modes: map[Mode]*Report{
		ModeHybrid: {
			Overall: Metrics{Recall5: 0.5, Recall10: 0.75, MRR: 0.25, NDCG10: 0.125, Queries: 2},
			ByKind:  map[string]Metrics{"name": {Recall5: 1, Recall10: 1, MRR: 1, NDCG10: 1, Queries: 1}},
		},
	}}
	got, err := RenderReport(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"| hybrid | 50.0 | 75.0 | 25.0 | 12.5 | 0 |",
		"| hybrid | name | 1 | 100.0 | 100.0 | 100.0 | 100.0 |",
		"| dense | not recorded |",
		"| hybrid_rerank | not recorded: set LLM_SEMANTIC_RERANKER_API_URL |",
		"`m`", "`abc`", "2 queries",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
	if _, err := RenderReport(&Results{Modes: map[Mode]*Report{}}); err == nil {
		t.Error("RenderReport rendered results with no modes")
	}
}

// Defends WriteResults as the one rebaseline: it writes the JSON and the
// report rendered from that same JSON, so the two cannot disagree.
func TestWriteResultsWritesTheReportBeside(t *testing.T) {
	dir := t.TempDir()
	r := fixtureBaseline(t)
	path := filepath.Join(dir, ResultsFile)
	if err := WriteResults(path, r); err != nil {
		t.Fatal(err)
	}
	var back Results
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	report, err := os.ReadFile(filepath.Join(dir, ReportFile))
	if err != nil {
		t.Fatal(err)
	}
	want, err := RenderReport(&back)
	if err != nil {
		t.Fatal(err)
	}
	if string(report) != want {
		t.Errorf("written report does not match the written JSON:\n%s", report)
	}
}
