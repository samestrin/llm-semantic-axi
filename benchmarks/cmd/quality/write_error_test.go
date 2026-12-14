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
