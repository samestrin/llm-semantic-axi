package commands

import (
	"slices"
	"strings"
	"testing"
)

// TestReadmeFirstRunMatchesSetupCheck defends the README's Ollama first run
// against drifting from `setup --check-embedder ollama`: a reader who follows
// one and is then told something else by the other cannot tell which is right.
// It also keeps two promises (no bundled model, no larger default binary) and
// one limit (an index of one directory answers for that directory only).
func TestReadmeFirstRunMatchesSetupCheck(t *testing.T) {
	quickStart := publicDocSection(t, readPublicDoc(t, "README.md"), "Quick start", "README.md")
	_, section, ok := strings.Cut(quickStart, "\n### First run in five minutes\n")
	if !ok {
		t.Fatal("README.md ## Quick start has no ### First run in five minutes section")
	}
	section, _, _ = strings.Cut(section, "\n### ")
	if !strings.Contains(quickStart, "(#first-run-in-five-minutes)") {
		t.Error("README.md ## Quick start does not link its first run section, so a reader with no endpoint stops at the first block")
	}

	blocks := readmeCodeBlocks(section)
	if len(blocks) < 2 {
		t.Fatalf("the first run section has %d code blocks, want the commands and then their output", len(blocks))
	}
	var commands []string
	for _, line := range blocks[0] {
		line, _, _ = strings.Cut(line, " #")
		commands = append(commands, strings.TrimSpace(line))
	}

	// The lines the check itself prints for a user who has configured nothing,
	// then the check, then the index: indexing before the check would send a
	// reader into the failure the check exists to explain.
	res := newSetupCheckResult(defaultAPIURL, false, "")
	want := append([]string{res.Pull}, res.Env...)
	want = append(want, "llm-semantic setup --check-embedder ollama --plain", "llm-semantic index pkg --plain")
	last := -1
	for _, w := range want {
		i := slices.Index(commands, w)
		if i < 0 {
			t.Errorf("the first run commands do not include %q", w)
			continue
		}
		if i < last {
			t.Errorf("the first run runs %q too early", w)
		}
		last = i
	}

	// Cross-file batching stores no call edges, so the callers step would come
	// back empty.
	if strings.Contains(section, "--embed-batch-size") {
		t.Error("the first run uses --embed-batch-size, which stores no call edges")
	}

	for _, claim := range []string{
		"No model is bundled",
		"The default binary size is unchanged",
		"answers for that directory only",
	} {
		if !strings.Contains(section, claim) {
			t.Errorf("the first run section no longer says %q", claim)
		}
	}
}
