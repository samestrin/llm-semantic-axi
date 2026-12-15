package quality

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/benchmarks"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// failOn accepts every write but the nth (from 0), which it refuses, so a
// report that drops one write and carries on cannot pass for one that
// stopped. It counts the writes it is given in seen.
type failOn struct{ n, seen int }

func (f *failOn) Write(p []byte) (int, error) {
	f.seen++
	if f.seen-1 == f.n {
		return 0, errors.New("disk full")
	}
	return len(p), nil
}

// Defends `make bench-quality` against a summary that lost its header line
// and still returned nil: the header was written straight to w unchecked, so
// only a failure inside the table reached the caller.
func TestWriteSummaryReturnsAnyFailedWrite(t *testing.T) {
	r := twoCountResults()
	count := &failOn{n: -1}
	if err := WriteSummary(count, r); err != nil {
		t.Fatal(err)
	}
	writes := count.seen
	for n := 0; n < writes; n++ {
		if err := WriteSummary(&failOn{n: n}, r); err == nil {
			t.Fatalf("write %d of %d refused: WriteSummary returned nil", n+1, writes)
		}
	}
}

// Defends the quality index against a close that failed after indexing: the
// index is searched once Index returns, so a failed close is a failed index,
// not a set of chunks to score against.
func TestIndexReturnsAFailedClose(t *testing.T) {
	t.Cleanup(func() { closeIndex = (*semantic.SQLiteStorage).Close })
	closeIndex = func(s *semantic.SQLiteStorage) error {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
		return errors.New("close refused")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Index(context.Background(), root, filepath.Join(t.TempDir(), "index.db"))
	if err == nil || !strings.Contains(err.Error(), "close index") || !strings.Contains(err.Error(), "close refused") {
		t.Fatalf("err = %v, want the failed close", err)
	}
}

// failRemoval makes removeAll remove the directory but report a failure, and
// restores it when the test ends.
func failRemoval(t *testing.T) {
	t.Cleanup(func() { removeAll = os.RemoveAll })
	removeAll = func(path string) error {
		if err := os.RemoveAll(path); err != nil {
			t.Error(err)
		}
		return errors.New("removal refused")
	}
}

// Defends cache regeneration against leaving its scratch index behind
// unreported: a scratch directory it could not remove is an error.
func TestGenerateCacheReturnsAFailedScratchRemoval(t *testing.T) {
	failRemoval(t)
	server := httptest.NewServer(benchmarks.HashEmbedder{Dims: 8})
	defer server.Close()
	path := filepath.Join(t.TempDir(), "generated.cache")
	err := GenerateCache(context.Background(), writeRunnerCorpus(t), path, writeRunnerQueries(t), server.URL, "real-model")
	if err == nil || !strings.Contains(err.Error(), "remove scratch directory") || !strings.Contains(err.Error(), "removal refused") {
		t.Fatalf("err = %v, want the failed removal", err)
	}
}

// Defends Bench and Regenerate against leaving their scratch directory behind
// unreported: withCorpus returns a removal that failed after fn succeeded.
func TestWithCorpusReturnsAFailedScratchRemoval(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "corpus")
	cfg := BenchConfig{Repo: repo, Commit: git("rev-parse", "HEAD"), CorpusDir: filepath.Join(t.TempDir(), "corpus")}
	failRemoval(t)
	err := withCorpus(context.Background(), cfg, func(string, string) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "remove scratch directory") || !strings.Contains(err.Error(), "removal refused") {
		t.Fatalf("err = %v, want the failed removal", err)
	}
}
