//go:build linux

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Defends the command line: missing binaries, output directory or corpus
// roots are a usage error, not an empty comparison that exits 0.
func TestRunRefusesAnIncompleteCommandLine(t *testing.T) {
	for name, args := range map[string][]string{
		"no out":               {"-old", "a", "-new", "b", "-go", "."},
		"no old":               {"-new", "b", "-out", t.TempDir(), "-go", "."},
		"no corpora":           {"-old", "a", "-new", "b", "-out", t.TempDir()},
		"bad flag":             {"-nope"},
		"bad exclude":          {"-old", "a", "-new", "b", "-out", t.TempDir(), "-go", ".", "-exclude", "go"},
		"exclude without root": {"-old", "a", "-new", "b", "-out", t.TempDir(), "-go", ".", "-exclude", "rust:a.rs"},
	} {
		var stderr bytes.Buffer
		if code := run(args, &bytes.Buffer{}, &stderr); code != 2 {
			t.Errorf("%s: exit %d, want 2 (%s)", name, code, stderr.String())
		}
	}
}

// Defends the exit code: a comparison that fails (here, binaries that do not
// exist) exits 1 with the reason and writes no results.
func TestRunExitsOneWhenTheComparisonFails(t *testing.T) {
	root, out := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	code := run([]string{"-old", filepath.Join(root, "missing-old"), "-new", filepath.Join(root, "missing-new"), "-out", out, "-go", root, "-exclude", "go:a.go"}, &bytes.Buffer{}, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "index-cost:") {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Errorf("a failed comparison wrote %d files", len(entries))
	}
}
