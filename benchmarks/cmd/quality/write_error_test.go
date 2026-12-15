package main

import (
	"bytes"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/benchmarks"
)

// refusingWriter refuses every write.
type refusingWriter struct{}

func (refusingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// Defends `make bench-quality-generate` against exiting 0 when its one line
// of output, the model and size of the cache it wrote, never reached stdout.
func TestGenerateFailsWhenItsReportCannotBeWritten(t *testing.T) {
	f := newFixture(t)
	server := httptest.NewServer(benchmarks.HashEmbedder{Dims: 16})
	defer server.Close()
	var stderr bytes.Buffer
	args := []string{"-repo", f.repo, "-commit", f.commit, "-dir", f.dir, "-corpus-dir", f.corpus,
		"-generate", "-api-url", server.URL, "-model", "fake-real-model"}
	if code := run(args, refusingWriter{}, &stderr); code != 1 {
		t.Fatalf("exit %d, want 1; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "disk full") {
		t.Errorf("stderr = %q, want it to name the failure", stderr.String())
	}
}

// failOn accepts every write but the nth (from 0), which it refuses. It
// counts the writes it is given in seen.
type failOn struct{ n, seen int }

func (f *failOn) Write(p []byte) (int, error) {
	f.seen++
	if f.seen-1 == f.n {
		return 0, errors.New("disk full")
	}
	return len(p), nil
}

// Defends `make bench-quality-write` against exiting 0 when its last line,
// naming the baseline and report it wrote, never reached stdout.
func TestWriteFailsWhenItsLastLineCannotBeWritten(t *testing.T) {
	t.Setenv("LLM_SEMANTIC_RERANKER_API_URL", "")
	f := newFixture(t)
	if _, stderr, code := f.generate(t, "fake-real-model"); code != 0 {
		t.Fatalf("generate exit %d: %s", code, stderr)
	}
	args := []string{"-repo", f.repo, "-commit", f.commit, "-dir", f.dir, "-corpus-dir", f.corpus, "-write"}
	count := &failOn{n: -1}
	var stderr bytes.Buffer
	if code := run(args, count, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	stderr.Reset()
	if code := run(args, &failOn{n: count.seen - 1}, &stderr); code != 1 {
		t.Fatalf("last of %d writes refused: exit %d, want 1; stderr: %s", count.seen, code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "disk full") {
		t.Errorf("stderr = %q, want it to name the failure", stderr.String())
	}
}
