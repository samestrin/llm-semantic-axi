package semantic

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCollectGitHistoryCountsAndFixCommits defends the line-range commit count
// and newest-first whole-word fix filter on a repository with known commits.
func TestCollectGitHistoryCountsAndFixCommits(t *testing.T) {
	repo := t.TempDir()
	gitRun(t, repo, "init")
	path := filepath.Join(repo, "target.go")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, repo, "add", "target.go")
	}
	subjects := []string{
		"initial implementation",
		"prefix only",
		"debug only",
		"Fix parser and BUG handling",
		"ordinary change",
		"Revert prior change",
	}
	hashes := make([]string, 0, len(subjects))
	for i, subject := range subjects {
		write("package fixture\n\nfunc Target() {\n\tprintln(\"change " + string(rune('0'+i)) + "\")\n}\n")
		gitRun(t, repo, "commit", "-m", subject)
		hashes = append(hashes, gitHead(t, repo))
	}

	got := CollectGitHistory(context.Background(), repo, []HistorySymbol{{
		Sym: "target-sym", Name: "Target", FilePath: "target.go", StartLine: 3, EndLine: 5,
	}})
	if got.Status != "ok" || got.Detail != "" {
		t.Fatalf("CollectGitHistory status = %+v, want ok", got)
	}
	if len(got.Symbols) != 1 {
		t.Fatalf("history symbols = %+v, want one", got.Symbols)
	}
	entry := got.Symbols[0]
	if entry.Commits != len(subjects) {
		t.Errorf("commits = %d, want %d", entry.Commits, len(subjects))
	}
	if len(entry.FixCommits) != 2 {
		t.Fatalf("fix commits = %+v, want only whole-word fix/bug/revert subjects", entry.FixCommits)
	}
	if entry.FixCommits[0].Hash != hashes[5] || entry.FixCommits[0].Subject != subjects[5] ||
		entry.FixCommits[1].Hash != hashes[3] || entry.FixCommits[1].Subject != subjects[3] {
		t.Errorf("fix commits = %+v, want newest first with exact hashes and subjects", entry.FixCommits)
	}
	if entry.Name != "Target" || entry.File != "target.go" || entry.Line != 3 || entry.Sym != "target-sym" {
		t.Errorf("history identity = %+v", entry)
	}
}

// TestCollectGitHistoryLimitsFixCommits defends the three-fix cap without
// limiting the total number of commits counted for the symbol.
func TestCollectGitHistoryLimitsFixCommits(t *testing.T) {
	repo := t.TempDir()
	gitRun(t, repo, "init")
	path := filepath.Join(repo, "target.go")
	for i, subject := range []string{"fix one", "fix two", "bug three", "revert four"} {
		body := "package fixture\nfunc Target() {\n\tprintln(" + string(rune('1'+i)) + ")\n}\n"
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, repo, "add", "target.go")
		gitRun(t, repo, "commit", "-m", subject)
	}
	got := CollectGitHistory(context.Background(), repo, []HistorySymbol{{Name: "Target", FilePath: "target.go", StartLine: 2, EndLine: 4}})
	if got.Status != "ok" || len(got.Symbols) != 1 || got.Symbols[0].Commits != 4 || len(got.Symbols[0].FixCommits) != 3 {
		t.Fatalf("history = %+v, want four commits and three fixes", got)
	}
	for i, want := range []string{"revert four", "bug three", "fix two"} {
		if got.Symbols[0].FixCommits[i].Subject != want {
			t.Errorf("fix %d = %q, want %q", i, got.Symbols[0].FixCommits[i].Subject, want)
		}
	}
}

// TestCollectGitHistoryNotARepo defends the explicit non-git status rather than
// reporting a successful symbol with zero commits.
func TestCollectGitHistoryNotARepo(t *testing.T) {
	got := CollectGitHistory(context.Background(), t.TempDir(), []HistorySymbol{{Name: "Target", FilePath: "target.go", StartLine: 1, EndLine: 2}})
	if got.Status != "not_a_git_repo" || len(got.Symbols) != 0 {
		t.Errorf("history = %+v, want not_a_git_repo without invented symbols", got)
	}
}

// TestCollectGitHistoryTimeout defends a bounded git call and its explicit
// timeout status, with no partial counts presented as a successful answer.
func TestCollectGitHistoryTimeout(t *testing.T) {
	repo := t.TempDir()
	gitRun(t, repo, "init")
	if err := os.WriteFile(filepath.Join(repo, "target.go"), []byte("package fixture\nfunc Target() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "target.go")
	gitRun(t, repo, "commit", "-m", "initial")
	old := gitHistoryTimeout
	gitHistoryTimeout = time.Nanosecond
	t.Cleanup(func() { gitHistoryTimeout = old })
	got := CollectGitHistory(context.Background(), repo, []HistorySymbol{{Name: "Target", FilePath: "target.go", StartLine: 2, EndLine: 2}})
	if got.Status != "timeout" || got.Detail == "" || len(got.Symbols) != 0 {
		t.Errorf("history = %+v, want timeout with detail and no zero-count symbols", got)
	}
}

// TestCollectGitHistoryFailure defends git_failed with actionable detail when
// git rejects a stored line range.
func TestCollectGitHistoryFailure(t *testing.T) {
	repo := t.TempDir()
	gitRun(t, repo, "init")
	if err := os.WriteFile(filepath.Join(repo, "target.go"), []byte("package fixture\nfunc Target() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "target.go")
	gitRun(t, repo, "commit", "-m", "initial")
	got := CollectGitHistory(context.Background(), repo, []HistorySymbol{{Name: "Target", FilePath: "target.go", StartLine: 0, EndLine: 0}})
	if got.Status != "git_failed" || !strings.Contains(got.Detail, "target.go") || len(got.Symbols) != 0 {
		t.Errorf("history = %+v, want git_failed detail naming the path", got)
	}
}
