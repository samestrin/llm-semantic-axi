package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic/treesitter"
)

// callEdgeLanguages names every language whose chunker records call edges, as
// the help, setup and skill text must list them.
var callEdgeLanguages = []string{"Go", "JavaScript", "TypeScript", "Python", "Rust", "Java", "C#", "Kotlin", "C", "C++", "PHP", "Ruby"}

// namesLanguage reports whether text names lang as a whole word, so "Java" is
// not found inside "JavaScript".
func namesLanguage(text, lang string) bool {
	return regexp.MustCompile(`(^|[^A-Za-z])` + regexp.QuoteMeta(lang) + `($|[^A-Za-z#+])`).MatchString(text)
}

// edgeExtensions returns the registered extensions whose chunker records call
// edges: it implements semantic.RefExtractor once the parse-error fallback is
// unwrapped, since every *treesitter.Fallback implements it whatever it wraps.
func edgeExtensions(factory *semantic.ChunkerFactory) map[string]bool {
	edges := map[string]bool{}
	for _, e := range factory.SupportedExtensions() {
		c, _ := factory.GetChunker(e)
		if w, ok := c.(*treesitter.Fallback); ok {
			c = w.Unwrap()
		}
		if _, ok := c.(semantic.RefExtractor); ok {
			edges[e] = true
		}
	}
	return edges
}

// edgeCellMismatches reports each table row whose call-edges cell disagrees
// with edges: "yes" where the chunker records none, "no" where it does.
func edgeCellMismatches(table map[string]string, edges map[string]bool) []string {
	var bad []string
	for e, cell := range table {
		want := "no"
		if edges[e] {
			want = "yes"
		}
		if cell != want {
			bad = append(bad, fmt.Sprintf(".%s call edges = %q, want %q", e, cell, want))
		}
	}
	sort.Strings(bad)
	return bad
}

// languageTablePath is the page the language table lives on. It moved out of
// README.md into docs/languages.md; the guard followed it, so the table cannot
// drift from RegisterAllChunkers wherever it is published.
const languageTablePath = "docs/languages.md"

// parseLanguageTable returns extension -> call-edges cell from the
// "## Language table" table in docs/languages.md.
func parseLanguageTable(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", languageTablePath))
	if err != nil {
		t.Fatalf("read %s: %v", languageTablePath, err)
	}
	_, section, ok := strings.Cut(string(data), "\n## Language table\n")
	if !ok {
		t.Fatalf("%s has no \"## Language table\" section", languageTablePath)
	}
	if k := strings.Index(section, "\n## "); k >= 0 {
		section = section[:k]
	}
	extRe := regexp.MustCompile("`\\.([A-Za-z0-9]+)`")
	got := map[string]string{}
	for _, line := range strings.Split(section, "\n") {
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if len(cells) != 4 {
			continue
		}
		for _, m := range extRe.FindAllStringSubmatch(cells[1], -1) {
			if _, dup := got[m[1]]; dup {
				t.Errorf("%s lists .%s twice", languageTablePath, m[1])
			}
			got[m[1]] = strings.TrimSpace(cells[3])
		}
	}
	return got
}

// Defends against the published language table drifting from
// RegisterAllChunkers: an extension registered without a row (or a row for one
// that is not registered) fails, and a row may claim call edges only when its
// registered chunker records them. The table now lives in docs/languages.md; the test
// keeps its name so the guard is findable by the name the docs and changelog
// already cite.
func TestReadmeLanguageTable_MatchesRegisteredExtensions(t *testing.T) {
	factory := semantic.NewChunkerFactory()
	RegisterAllChunkers(factory)
	registered := map[string]bool{}
	for _, e := range factory.SupportedExtensions() {
		registered[e] = true
	}

	table := parseLanguageTable(t)

	var missing, extra []string
	for e := range registered {
		if _, ok := table[e]; !ok {
			missing = append(missing, e)
		}
	}
	for e := range table {
		if !registered[e] {
			extra = append(extra, e)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		t.Errorf("registered but missing from %s language table: %v", languageTablePath, missing)
	}
	if len(extra) > 0 {
		t.Errorf("in %s language table but not registered: %v", languageTablePath, extra)
	}

	for _, m := range edgeCellMismatches(table, edgeExtensions(factory)) {
		t.Errorf("%s in %s", m, languageTablePath)
	}
}

// stubChunker records no edges; wrapped in the fallback it stands for a
// language whose wrapper implements RefExtractor but whose chunker does not.
type stubChunker struct{ exts []string }

func (s stubChunker) SupportedExtensions() []string { return s.exts }
func (stubChunker) Chunk(string, []byte) ([]semantic.Chunk, error) {
	return nil, nil
}

// TestEdgeCellsAreDerivedFromTheChunkers defends the language-table guard
// itself: it once checked a hard-coded list of edge extensions, so a chunker
// gaining edges (or a wrapper hiding their absence) never reached it. The
// derivation must see through the fallback, and the check must fail both
// ways: "yes" for a chunker that records no edges, "no" for one that does.
func TestEdgeCellsAreDerivedFromTheChunkers(t *testing.T) {
	factory := semantic.NewChunkerFactory()
	treesitter.MustRegister(factory, treesitter.WithFallback(stubChunker{exts: []string{"stub"}}))
	if edgeExtensions(factory)["stub"] {
		t.Error("a fallback-wrapped chunker without ExtractRefs counted as recording edges")
	}

	RegisterAllChunkers(factory)
	edges := edgeExtensions(factory)
	for _, e := range []string{"go", "py", "rs", "ts", "js", "java", "cs", "kt", "c", "cpp", "h", "rb"} {
		if !edges[e] {
			t.Errorf(".%s: registered chunker records edges but was not derived as an edge extension", e)
		}
	}
	// Markdown is the probe for a chunker with no edges: it is not a
	// tree-sitter language, so no call-edges task will flip it.
	if edges["md"] {
		t.Error(".md: registered chunker records no edges but was derived as an edge extension")
	}

	if bad := edgeCellMismatches(map[string]string{"md": "yes"}, edges); len(bad) != 1 {
		t.Errorf("a yes row for a chunker with no edges gave %v, want one mismatch", bad)
	}
	if bad := edgeCellMismatches(map[string]string{"java": "no"}, edges); len(bad) != 1 {
		t.Errorf("a no row for a chunker that records edges gave %v, want one mismatch", bad)
	}
	if bad := edgeCellMismatches(map[string]string{"java": "yes", "md": "no"}, edges); len(bad) != 0 {
		t.Errorf("a correct table gave %v, want none", bad)
	}
}
