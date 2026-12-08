package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/benchmarks"
	"github.com/samestrin/llm-semantic-axi/v2/benchmarks/quality"
)

const sampleSource = `package sample

// Authenticate validates a bearer token.
func Authenticate(token string) error { return nil }

// RenderInvoice formats an invoice for a customer.
func RenderInvoice(customer string) string { return customer }
`

const sampleQueries = `queries:
  - id: auth
    kind: concept
    queries: [How is a bearer token authenticated?]
    labels: [{file: sample.go, symbol: Authenticate, line: 4, grade: 2}]
  - id: invoice
    kind: name
    queries: [RenderInvoice]
    labels: [{file: sample.go, symbol: RenderInvoice, line: 7, grade: 2}]
`

// fixture is a one-commit corpus repository and a benchmark directory holding
// the query set, laid out the way the Make targets pass them.
type fixture struct {
	repo, commit, dir, corpus string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "sample.go"), []byte(sampleSource), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitRun("init", "-q")
	gitRun("add", ".")
	gitRun("commit", "-q", "-m", "corpus")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "quality"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "quality", quality.QueriesFile), []byte(sampleQueries), 0o644); err != nil {
		t.Fatal(err)
	}
	// One checkout path per test, shared by its generate and score runs, as
	// benchmarks.CheckoutDir is shared by the real ones.
	corpus := filepath.Join(t.TempDir(), "corpus")
	return fixture{repo: repo, commit: gitRun("rev-parse", "HEAD"), dir: dir, corpus: corpus}
}

func (f fixture) run(t *testing.T, extra ...string) (string, string, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	args := append([]string{"-repo", f.repo, "-commit", f.commit, "-dir", f.dir, "-corpus-dir", f.corpus}, extra...)
	code := run(args, &stdout, &stderr)
	return stdout.String(), stderr.String(), code
}

// generate fills the fixture's cache from a fake embedder that is closed
// before returning, so a later run that still needs it fails.
func (f fixture) generate(t *testing.T, model string) (string, string, int) {
	t.Helper()
	server := httptest.NewServer(benchmarks.HashEmbedder{Dims: 16})
	defer server.Close()
	return f.run(t, "-generate", "-api-url", server.URL, "-model", model)
}

// Defends `make bench-quality-generate` against a regeneration whose output
// does not say which model produced the vectors, so a cache from the wrong
// model could be committed unnoticed.
func TestGenerateNamesTheModelItWrote(t *testing.T) {
	f := newFixture(t)
	stdout, stderr, code := f.generate(t, "fake-real-model")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	cache, err := quality.LoadCache(filepath.Join(f.dir, "quality", quality.CacheFile))
	if err != nil {
		t.Fatal(err)
	}
	if cache.Model != "fake-real-model" || cache.Dimensions != 16 {
		t.Fatalf("cache = %s/%d", cache.Model, cache.Dimensions)
	}
	for _, want := range []string{"fake-real-model", "16 dimensions"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("generate output does not name %q:\n%s", want, stdout)
		}
	}
}

// Defends regeneration against silently falling back to some endpoint (or to
// nothing) when none was given.
func TestGenerateRefusesWithoutAnEndpoint(t *testing.T) {
	t.Setenv("LLM_SEMANTIC_API_URL", "")
	f := newFixture(t)
	_, stderr, code := f.run(t, "-generate")
	if code == 0 {
		t.Fatal("generate with no endpoint exited 0")
	}
	if !strings.Contains(stderr, "LLM_SEMANTIC_API_URL") {
		t.Errorf("error does not say how to name an endpoint: %s", stderr)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "quality", quality.CacheFile)); !os.IsNotExist(err) {
		t.Errorf("a cache was written: %v", err)
	}
}

// Defends `make bench-quality`: it runs with the embedding endpoint gone,
// prints every mode's numbers, says the reranker mode was skipped rather than
// dropping it silently, and rewrites no baseline.
func TestBenchPrintsEveryModeOfflineAndWritesNothing(t *testing.T) {
	t.Setenv("LLM_SEMANTIC_RERANKER_API_URL", "")
	f := newFixture(t)
	if _, stderr, code := f.generate(t, "fake-real-model"); code != 0 {
		t.Fatalf("generate exit %d: %s", code, stderr)
	}
	stdout, stderr, code := f.run(t)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, want := range []string{"fake-real-model", "recall@5", "recall@10", "MRR", "nDCG@10"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, stdout)
		}
	}
	for _, mode := range []quality.Mode{quality.ModeDense, quality.ModeLexical, quality.ModeHybrid} {
		if !hasModeRow(stdout, mode) {
			t.Errorf("no numbers for %s:\n%s", mode, stdout)
		}
	}
	if hasModeRow(stdout, quality.ModeHybridRerank) {
		t.Errorf("hybrid_rerank printed numbers with no reranker:\n%s", stdout)
	}
	if !strings.Contains(stdout, "hybrid_rerank") || !strings.Contains(stdout, "LLM_SEMANTIC_RERANKER_API_URL") {
		t.Errorf("skipped reranker mode is not named with its switch:\n%s", stdout)
	}
	if _, err := os.Stat(filepath.Join(f.dir, quality.ResultsFile)); !os.IsNotExist(err) {
		t.Errorf("bench-quality wrote the baseline: %v", err)
	}
}

// hasModeRow reports a table row that starts with the mode and carries a
// numeric score, not just a mention of the mode name.
func hasModeRow(out string, mode quality.Mode) bool {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 5 && fields[0] == string(mode) && strings.Contains(fields[1], ".") {
			return true
		}
	}
	return false
}

// Defends `make bench-quality-write`, the one rebaseline command: it records
// the model, the corpus commit and every mode it ran, with the scores printed.
func TestWriteRecordsTheBaseline(t *testing.T) {
	t.Setenv("LLM_SEMANTIC_RERANKER_API_URL", "")
	f := newFixture(t)
	if _, stderr, code := f.generate(t, "fake-real-model"); code != 0 {
		t.Fatalf("generate exit %d: %s", code, stderr)
	}
	stdout, stderr, code := f.run(t, "-write")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	data, err := os.ReadFile(filepath.Join(f.dir, quality.ResultsFile))
	if err != nil {
		t.Fatal(err)
	}
	var got quality.Results
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Model != "fake-real-model" || got.Dimensions != 16 || got.CorpusCommit != f.commit {
		t.Errorf("results header = %s/%d/%s", got.Model, got.Dimensions, got.CorpusCommit)
	}
	for _, mode := range []quality.Mode{quality.ModeDense, quality.ModeLexical, quality.ModeHybrid} {
		report, ok := got.Modes[mode]
		if !ok || report.Overall.Queries != 2 {
			t.Errorf("%s: recorded %+v", mode, report)
		}
	}
	if _, ok := got.Modes[quality.ModeHybridRerank]; ok {
		t.Error("recorded a reranker mode that did not run")
	}
	if !hasModeRow(stdout, quality.ModeHybrid) {
		t.Errorf("write did not print the numbers it recorded:\n%s", stdout)
	}
	report, err := os.ReadFile(filepath.Join(f.dir, quality.ReportFile))
	if err != nil {
		t.Fatalf("write did not render the report: %v", err)
	}
	if want, _ := quality.RenderReport(&got); string(report) != want {
		t.Errorf("written report does not match the written baseline:\n%s", report)
	}
}

// Defends against a run that cannot find its cache reporting an empty or
// zero-score table instead of failing.
func TestBenchFailsWithoutACache(t *testing.T) {
	f := newFixture(t)
	stdout, stderr, code := f.run(t)
	if code == 0 {
		t.Fatalf("run with no cache exited 0:\n%s", stdout)
	}
	if !strings.Contains(stderr, quality.CacheFile) {
		t.Errorf("error does not name the cache: %s", stderr)
	}
}

// Defends `make bench-quality-generate` against an endpoint that is down
// reading as a regeneration: the run exits 1, names the failure, and leaves no
// cache behind for a later scoring run to trust.
func TestGenerateFailsAgainstAClosedServer(t *testing.T) {
	f := newFixture(t)
	server := httptest.NewServer(benchmarks.HashEmbedder{Dims: 16})
	server.Close()
	stdout, stderr, code := f.run(t, "-generate", "-api-url", server.URL, "-model", "fake-real-model")
	if code != 1 {
		t.Fatalf("generate against a closed server exited %d, want 1:\n%s", code, stdout)
	}
	if !strings.Contains(stderr, "quality:") {
		t.Errorf("failure is not reported: %s", stderr)
	}
	if strings.Contains(stdout, "wrote") {
		t.Errorf("a failed generate claimed to write: %s", stdout)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "quality", quality.CacheFile)); !os.IsNotExist(err) {
		t.Errorf("a cache was written: %v", err)
	}
}

// Defends `make bench-quality-write` against a baseline it could not write
// passing as rewritten. The results path is a directory, so the write fails
// for root too, and the report beside it must not be written either: a report
// with no JSON under it would describe a baseline that does not exist.
func TestWriteFailsOnAnUnwritablePath(t *testing.T) {
	t.Setenv("LLM_SEMANTIC_RERANKER_API_URL", "")
	f := newFixture(t)
	if _, stderr, code := f.generate(t, "fake-real-model"); code != 0 {
		t.Fatalf("generate exit %d: %s", code, stderr)
	}
	results := filepath.Join(f.dir, quality.ResultsFile)
	if err := os.Mkdir(results, 0o755); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := f.run(t, "-write")
	if code != 1 {
		t.Fatalf("write to an unwritable path exited %d, want 1:\n%s", code, stdout)
	}
	if !strings.Contains(stderr, quality.ResultsFile) {
		t.Errorf("error does not name the path it could not write: %s", stderr)
	}
	if strings.Contains(stdout, "wrote") {
		t.Errorf("a failed write claimed to write: %s", stdout)
	}
	if info, err := os.Stat(results); err != nil || !info.IsDir() {
		t.Errorf("%s was replaced: %v", results, err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, quality.ReportFile)); !os.IsNotExist(err) {
		t.Errorf("a report was written with no baseline under it: %v", err)
	}
}
