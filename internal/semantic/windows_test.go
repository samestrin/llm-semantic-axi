package semantic

import (
	"strings"
	"testing"
)

// windowsFixture is a file with three named chunks: a comment above the first,
// two declarations between the first and second, and a gap of only whitespace
// between the second and third.
const windowsFixture = "// header\n" + // 1
	"fun a() {\n" + // 2  chunk a
	"}\n" + // 3
	"val x = 1\n" + // 4
	"val y = 2\n" + // 5
	"fun b() {\n" + // 6  chunk b
	"}\n" + // 7
	"   \n" + // 8
	"\t\n" + // 9
	"fun c() {\n" + // 10 chunk c
	"}" // 11

func windowsFixtureChunks() []Chunk {
	return []Chunk{
		{FilePath: "w.kt", Name: "a", StartLine: 2, EndLine: 3},
		{FilePath: "w.kt", Name: "b", StartLine: 6, EndLine: 7},
		{FilePath: "w.kt", Name: "c", StartLine: 10, EndLine: 11},
	}
}

// TestWindowUncovered_GapsWindowedWithFileLines defends the shared windowing
// helper GoChunker needs (epic 59): each non-blank run no chunk covers becomes
// a text window numbered by its lines in the file, not by its lines in the run,
// so a search hit points at the right place.
func TestWindowUncovered_GapsWindowedWithFileLines(t *testing.T) {
	got := WindowUncovered("w.kt", []byte(windowsFixture), windowsFixtureChunks(), "kotlin", NewGenericChunker(GenericMaxChunkSize))

	if len(got) != 2 {
		t.Fatalf("want 2 windows (line 1, lines 4-5), got %d: %+v", len(got), got)
	}
	want := []struct {
		start, end int
		content    string
	}{
		{1, 1, "// header"},
		{4, 5, "val x = 1\nval y = 2"},
	}
	for i, w := range want {
		g := got[i]
		if g.StartLine != w.start || g.EndLine != w.end {
			t.Errorf("window %d: lines %d-%d, want %d-%d", i, g.StartLine, g.EndLine, w.start, w.end)
		}
		if g.Content != w.content {
			t.Errorf("window %d: content %q, want %q", i, g.Content, w.content)
		}
		if g.Type != ChunkFile {
			t.Errorf("window %d: type %q, want %q", i, g.Type, ChunkFile)
		}
		if g.ID != g.GenerateID() {
			t.Errorf("window %d: ID %q was not regenerated after renumbering (want %q)", i, g.ID, g.GenerateID())
		}
	}
}

// TestWindowUncovered_WhitespaceGapSkipped defends against indexing the blank
// space between definitions as if it were dropped code: a run holding only
// spaces and tabs yields no window.
func TestWindowUncovered_WhitespaceGapSkipped(t *testing.T) {
	got := WindowUncovered("w.kt", []byte(windowsFixture), windowsFixtureChunks(), "kotlin", NewGenericChunker(GenericMaxChunkSize))
	for _, w := range got {
		if w.StartLine <= 9 && w.EndLine >= 8 {
			t.Errorf("whitespace-only lines 8-9 were windowed: %+v", w)
		}
		if strings.TrimSpace(w.Content) == "" {
			t.Errorf("empty window: %+v", w)
		}
	}
}

// TestWindowUncovered_StampsLanguage defends a language-filtered search
// finding a file's windows beside its named chunks: the windows carry the
// language passed in (`kotlin`), not the generic chunker's guess from the
// extension (`kt`). An empty language keeps the generic chunker's.
func TestWindowUncovered_StampsLanguage(t *testing.T) {
	generic := NewGenericChunker(GenericMaxChunkSize)
	for _, w := range WindowUncovered("w.kt", []byte(windowsFixture), windowsFixtureChunks(), "kotlin", generic) {
		if w.Language != "kotlin" {
			t.Errorf("window at line %d: language %q, want %q", w.StartLine, w.Language, "kotlin")
		}
	}

	unstamped := WindowUncovered("w.kt", []byte(windowsFixture), windowsFixtureChunks(), "", generic)
	if len(unstamped) == 0 {
		t.Fatal("no windows with an empty language")
	}
	wantLang := LanguageFromExtension("w.kt")
	for _, w := range unstamped {
		if w.Language != wantLang {
			t.Errorf("window at line %d: language %q, want the generic chunker's %q", w.StartLine, w.Language, wantLang)
		}
	}
}
