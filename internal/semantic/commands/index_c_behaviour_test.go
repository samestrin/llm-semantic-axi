package commands

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

const cIndexSource = `#include <stdio.h>

struct Point {
    int x;
};

enum Color { RED, GREEN };

typedef struct {
    int id;
} Record;

static char *dup_string(const char *s) {
    return 0;
}
`

// TestRunIndexStoresCDefinitionsWithNamesAndLines is T5's "done when": a .c
// file indexed end to end must leave rows with the right names and line
// ranges. Before the C chunker `.c` had no chunker, so the file was skipped and
// the index held no row for it at all.
func TestRunIndexStoresCDefinitionsWithNamesAndLines(t *testing.T) {
	dir := newWorkspace(t)
	useEmbedder(t, newFakeEmbedder(t))
	writeFile(t, filepath.Join(dir, "sample.c"), cIndexSource)

	out := runIndexIn(t, ".", indexOpts{skipCalibration: true})
	if strings.Contains(out, "text windows") {
		t.Errorf("a clean C file fell back to text windows:\n%s", out)
	}

	got := map[string][2]int{}
	for _, c := range storedChunks(t)["sample.c"] {
		got[c.Name] = [2]int{c.StartLine, c.EndLine}
	}
	// "sample" is the clean-parse text window holding the #include line,
	// which no named chunk covers (Epic 57 T2).
	want := map[string][2]int{"sample": {1, 2}, "Point": {3, 5}, "Color": {7, 7}, "Record": {9, 11}, "dup_string": {13, 15}}
	if len(got) != len(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	for name, lines := range want {
		if got[name] != lines {
			t.Errorf("%s lines = %v, want %v", name, got[name], lines)
		}
	}
	for _, c := range storedChunks(t)["sample.c"] {
		if c.Type == semantic.ChunkFile && c.StartLine != 1 {
			t.Errorf("%s stored as a text window at line %d; only the #include line is outside every definition", c.Name, c.StartLine)
		}
	}
}
