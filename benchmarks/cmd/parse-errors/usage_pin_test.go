package main

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestUsageRustRootIsTheEdgeAuditPin defends the Rust corpus pin: the usage
// comment's -rust root must be a checkout of the repository and commit that
// ../edge-audit/corpora.json pins. A live cargo registry root changes as crates
// are fetched, so two runs over it can measure different files under one flag.
func TestUsageRustRootIsTheEdgeAuditPin(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	usage, _, ok := strings.Cut(string(src), "\npackage main")
	if !ok {
		t.Fatal("main.go has no package clause")
	}

	var file struct {
		Corpora []struct {
			Language string `json:"language"`
			RepoURL  string `json:"repo_url"`
			Commit   string `json:"commit"`
		} `json:"corpora"`
	}
	data, err := os.ReadFile("../edge-audit/corpora.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	var wantURL, wantCommit string
	for _, c := range file.Corpora {
		if c.Language == "rust" {
			wantURL, wantCommit = c.RepoURL, c.Commit
		}
	}
	if wantURL == "" || wantCommit == "" {
		t.Fatal("corpora.json pins no rust repository and commit")
	}

	m := regexp.MustCompile(`(?m)^//\s+-rust\s+(\S+) \\$`).FindStringSubmatch(usage)
	if m == nil {
		t.Fatal("usage comment has no -rust root")
	}
	root := regexp.QuoteMeta(m[1])

	clone := regexp.MustCompile(`(?m)^//\s+git clone (\S+) ` + root + `$`).FindStringSubmatch(usage)
	if clone == nil {
		t.Fatalf("usage comment does not say how to clone the -rust root %q", m[1])
	}
	if clone[1] != wantURL {
		t.Errorf("usage clones %s, corpora.json pins %s", clone[1], wantURL)
	}
	checkout := regexp.MustCompile(`(?m)^//\s+git -C ` + root + ` checkout ([0-9a-f]{40})$`).FindStringSubmatch(usage)
	if checkout == nil {
		t.Fatalf("usage comment does not check the -rust root %q out at a full commit", m[1])
	}
	if checkout[1] != wantCommit {
		t.Errorf("usage checks out %s, corpora.json pins %s", checkout[1], wantCommit)
	}
}
