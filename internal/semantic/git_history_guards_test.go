package semantic

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCollectGitHistoryOutsideRepo defends the containment check on stored
// paths: a file outside the git root must fail as outside the repository, not
// reach git log. Git also rejects such a path, so the test pins the detail text;
// git_failed alone would pass with the check deleted.
func TestCollectGitHistoryOutsideRepo(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	if err := os.Mkdir(repo, 0755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "init")
	body := []byte("package fixture\nfunc Target() {}\n")
	for _, path := range []string{filepath.Join(repo, "target.go"), filepath.Join(parent, "outside.go")} {
		if err := os.WriteFile(path, body, 0644); err != nil {
			t.Fatal(err)
		}
	}
	gitRun(t, repo, "add", "target.go")
	gitRun(t, repo, "commit", "-m", "initial")

	for name, stored := range map[string]string{
		"absolute":    filepath.Join(parent, "outside.go"),
		"relative":    filepath.Join("..", "outside.go"),
		"parent only": "..",
	} {
		t.Run(name, func(t *testing.T) {
			got := CollectGitHistory(context.Background(), repo, []HistorySymbol{
				{Name: "Target", FilePath: "target.go", StartLine: 2, EndLine: 2},
				{Name: "Outside", FilePath: stored, StartLine: 2, EndLine: 2},
			})
			if got.Status != "git_failed" || len(got.Symbols) != 0 {
				t.Errorf("history = %+v, want git_failed without partial symbols", got)
			}
			if !strings.Contains(got.Detail, "is outside git repository") {
				t.Errorf("detail = %q, want the containment check's own message", got.Detail)
			}
		})
	}
}

// TestHistoryRepoPathInsideRepo defends in-repo files from an over-broad
// containment check: a name that merely starts with ".." is not an escape.
func TestHistoryRepoPathInsideRepo(t *testing.T) {
	root := t.TempDir()
	for stored, want := range map[string]string{
		"target.go":                         "target.go",
		"..target.go":                       "..target.go",
		filepath.Join(root, "a", "file.go"): "a/file.go",
	} {
		got, err := historyRepoPath(root, root, stored)
		if err != nil || got != want {
			t.Errorf("historyRepoPath(%q) = %q, %v, want %q", stored, got, err, want)
		}
	}
}

// TestHistoryCommitHash defends the commit count from malformed git log lines.
// Each rejected value breaks exactly one rule, so deleting either the length
// check or the hex check turns a row red.
func TestHistoryCommitHash(t *testing.T) {
	sha1 := strings.Repeat("0123456789abcdef", 3)[:40]
	sha256 := strings.Repeat("0123456789abcdef", 4)
	tests := []struct {
		name string
		hash string
		want bool
	}{
		{"sha1", sha1, true},
		{"sha256", sha256, true},
		{"empty", "", false},
		{"one short of sha1", sha1[:39], false},
		{"one over sha1", sha1 + "0", false},
		{"one short of sha256", sha256[:63], false},
		{"one over sha256", sha256 + "0", false},
		{"below 0", sha1[:39] + "/", false},
		{"above 9", sha1[:39] + ":", false},
		{"below a", sha1[:39] + "`", false},
		{"above f", sha1[:39] + "g", false},
		{"uppercase hex", sha1[:39] + "A", false},
		{"non-hex first character", "g" + sha1[1:], false},
		{"non-hex sha256", sha256[:63] + "g", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := historyCommitHash(tt.hash); got != tt.want {
				t.Errorf("historyCommitHash(%q) = %v, want %v", tt.hash, got, tt.want)
			}
		})
	}
}
