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
// and newest-first fix filter on a repository with known commits, and pins the
// subject stems that filter counts: whole words alone missed "fixes" and "bugfix".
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
		t.Fatalf("fix commits = %+v, want only the fix/bug/revert subjects", entry.FixCommits)
	}
	if entry.FixCommits[0].Hash != hashes[5] || entry.FixCommits[0].Subject != subjects[5] ||
		entry.FixCommits[1].Hash != hashes[3] || entry.FixCommits[1].Subject != subjects[3] {
		t.Errorf("fix commits = %+v, want newest first with exact hashes and subjects", entry.FixCommits)
	}
	if entry.Name != "Target" || entry.File != "target.go" || entry.Line != 3 || entry.Sym != "target-sym" {
		t.Errorf("history identity = %+v", entry)
	}

	// One file per subject, so the three-fix cap cannot hide a stem.
	stems := []struct {
		subject string
		fix     bool
	}{
		{"fix parser", true},
		{"This fixes the parser", true},
		{"Fixed parser", true},
		{"bug in parser", true},
		{"Squash two bugs", true},
		{"bugfix: parser", true},
		{"revert parser", true},
		{"This reverts the parser", true},
		{"Reverted parser", true},
		{"prefix parser", false},
		{"prefixes and prefixed names", false},
		{"debug parser", false},
		{"fixture for parser", false},
	}
	symbols := make([]HistorySymbol, 0, len(stems))
	for i, stem := range stems {
		name := "stem" + string(rune('a'+i)) + ".go"
		if err := os.WriteFile(filepath.Join(repo, name), []byte("package fixture\n\nfunc Stem() {}\n"), 0644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, repo, "add", name)
		gitRun(t, repo, "commit", "-m", stem.subject)
		symbols = append(symbols, HistorySymbol{Name: "Stem", FilePath: name, StartLine: 3, EndLine: 3})
	}
	got = CollectGitHistory(context.Background(), repo, symbols)
	if got.Status != "ok" || len(got.Symbols) != len(stems) {
		t.Fatalf("stems history = %+v, want ok with %d symbols", got, len(stems))
	}
	for i, stem := range stems {
		entry := got.Symbols[i]
		if entry.Commits != 1 {
			t.Errorf("subject %q: commits = %d, want 1", stem.subject, entry.Commits)
		}
		if fix := len(entry.FixCommits) == 1; fix != stem.fix {
			t.Errorf("subject %q: counted as fix = %v, want %v", stem.subject, fix, stem.fix)
		}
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

// TestCollectGitHistoryWithoutGit defends a missing git binary being reported as
// git_failed with its cause: it used to read as "not a git repository".
func TestCollectGitHistoryWithoutGit(t *testing.T) {
	repo := t.TempDir()
	gitRun(t, repo, "init")
	t.Setenv("PATH", "")
	got := CollectGitHistory(context.Background(), repo, []HistorySymbol{{Name: "Target", FilePath: "target.go", StartLine: 1, EndLine: 2}})
	if got.Status != "git_failed" || !strings.Contains(got.Detail, "executable file not found") || len(got.Symbols) != 0 {
		t.Errorf("history = %+v, want git_failed with a detail naming the missing executable", got)
	}
}

// TestCollectGitHistoryRootFailures defends the line between git's own "not a git
// repository" and every other refusal, whatever language git speaks and whatever
// the refused path is called.
func TestCollectGitHistoryRootFailures(t *testing.T) {
	cases := []struct {
		name       string
		script     string
		wantStatus string
		wantDetail string
	}{
		{"localised git", localisedGit, "not_a_git_repo", ""},
		{"refused repository", "echo \"fatal: detected dubious ownership in repository at '/x'\" >&2; exit 128", "git_failed", "dubious ownership"},
		{"permission error on a misleading path", "echo \"fatal: error opening '/not a git repository/.git': Permission denied\" >&2; exit 128", "git_failed", "Permission denied"},
		{"silent failure", "exit 3", "git_failed", "exit status 3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubGit(t, tc.script)
			got := CollectGitHistory(context.Background(), t.TempDir(), []HistorySymbol{{Name: "Target", FilePath: "target.go", StartLine: 1, EndLine: 2}})
			if got.Status != tc.wantStatus || !strings.Contains(got.Detail, tc.wantDetail) || (tc.wantDetail == "") != (got.Detail == "") || len(got.Symbols) != 0 {
				t.Errorf("history = %+v, want %s with detail %q", got, tc.wantStatus, tc.wantDetail)
			}
		})
	}
}

// TestCheckStalenessNotGitInAnyLocale defends not_git for a user whose git is
// localised: the reason is read from git's message, so git must answer in English.
func TestCheckStalenessNotGitInAnyLocale(t *testing.T) {
	stubGit(t, localisedGit)
	if s := measureStaleness(context.Background(), "", t.TempDir(), nil); s.Reason != StalenessReasonNotGit {
		t.Errorf("staleness = %+v, want %s", s, StalenessReasonNotGit)
	}
}

// localisedGit answers outside a repository in German unless told LC_ALL=C.
const localisedGit = `if [ "$LC_ALL" = C ]; then
	echo "fatal: not a git repository (or any of the parent directories): .git" >&2
else
	echo "fatal: Kein Git-Repository (oder irgendeines der Elternverzeichnisse): .git" >&2
fi
exit 128`

// stubGit puts a git running script first on PATH, in a German locale.
func stubGit(t *testing.T, script string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("LC_ALL", "de_DE.UTF-8")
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
