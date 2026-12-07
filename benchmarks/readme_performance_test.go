package benchmarks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readmePath is the page the Performance table is copied into. The guard
// reads it the way internal/semantic/commands/readme_table_test.go reads its
// page: with a relative path out of the package directory.
const readmePath = "../README.md"

// sectionBody returns the body of a markdown section, from just after its
// heading line to the next "## " heading (or the end of the file). A marker on
// the first line is stripped exactly like one that follows other content, so
// neither case leaves the marker's trailing newline in the body.
func sectionBody(t *testing.T, doc, heading string) string {
	t.Helper()
	marker := heading + "\n"
	var body string
	switch {
	case strings.HasPrefix(doc, marker):
		body = doc[len(marker):]
	case strings.Contains(doc, "\n"+marker):
		body = doc[strings.Index(doc, "\n"+marker)+len("\n"+marker):]
	default:
		t.Fatalf("no %q section", heading)
	}
	if k := strings.Index(body, "\n## "); k >= 0 {
		body = body[:k]
	}
	return body
}

// tables returns every markdown table in a section as a group of its row
// lines, in order. Any non-table line ends the current group, so two separate
// tables in one section come back as two groups and a guard can name which
// table it is comparing instead of comparing one merged run of rows.
func tables(section string) [][]string {
	var all [][]string
	var cur []string
	for _, line := range strings.Split(section, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "|") {
			cur = append(cur, line)
			continue
		}
		if len(cur) > 0 {
			all = append(all, cur)
			cur = nil
		}
	}
	if len(cur) > 0 {
		all = append(all, cur)
	}
	return all
}

// Defends the copied Performance table: a figure typed into README.md by hand
// is a number no benchmark produced. The section's first table must match the
// generated benchmarks/results-performance.md row for row, so changing one
// figure fails here instead of shipping as measured.
func TestReadmePerformanceTableMatchesTheGeneratedResults(t *testing.T) {
	readme, err := os.ReadFile(readmePath)
	if err != nil {
		t.Fatalf("read %s: %v", readmePath, err)
	}
	got := tables(sectionBody(t, string(readme), "## Performance"))
	if len(got) == 0 || len(got[0]) == 0 {
		t.Fatalf("%s has no Performance table", readmePath)
	}

	generated, err := os.ReadFile(PerfResultsFile)
	if err != nil {
		t.Fatalf("read %s: %v", PerfResultsFile, err)
	}
	want := tables(sectionBody(t, string(generated), "# Performance"))
	if len(want) == 0 || len(want[0]) == 0 {
		t.Fatalf("%s has no Performance table", PerfResultsFile)
	}
	gotTable, wantTable := got[0], want[0]
	if len(gotTable) != len(wantTable) {
		t.Fatalf("%s Performance table has %d rows, %s has %d", readmePath, len(gotTable), PerfResultsFile, len(wantTable))
	}
	for i := range wantTable {
		if gotTable[i] != wantTable[i] {
			t.Errorf("%s Performance row %d does not match %s; run `make bench-perf` and copy the table\n want: %s\n  got: %s", readmePath, i+1, PerfResultsFile, wantTable[i], gotTable[i])
		}
	}
}

// qualityReportPath is the report the Performance section's quality table is
// copied from. It is quality.ReportFile in benchmarks/quality, which this
// package cannot import because that package imports this one, so the path is
// spelled out here next to the readme path it is read beside.
const qualityReportPath = "results-quality.md"

// Defends the copied search-quality table: the Performance section links the
// quality report with one line per mode, and those lines are copied from the
// generated benchmarks/results-quality.md, so a number typed by hand is a
// figure no benchmark produced. The section's second table must match the
// generated report's per-mode table row for row, so a rebaseline that forgets
// to copy the table fails here instead of shipping stale numbers.
func TestReadmeQualityTableMatchesTheGeneratedResults(t *testing.T) {
	readme, err := os.ReadFile(readmePath)
	if err != nil {
		t.Fatalf("read %s: %v", readmePath, err)
	}
	got := tables(sectionBody(t, string(readme), "## Performance"))
	if len(got) < 2 || len(got[1]) == 0 {
		t.Fatalf("%s Performance section has no search-quality table", readmePath)
	}

	generated, err := os.ReadFile(qualityReportPath)
	if err != nil {
		t.Fatalf("read %s: %v", qualityReportPath, err)
	}
	want := tables(sectionBody(t, string(generated), "# Search quality"))
	if len(want) == 0 || len(want[0]) == 0 {
		t.Fatalf("%s has no per-mode table", qualityReportPath)
	}
	gotTable, wantTable := got[1], want[0]
	if len(gotTable) != len(wantTable) {
		t.Fatalf("%s search-quality table has %d rows, %s has %d", readmePath, len(gotTable), qualityReportPath, len(wantTable))
	}
	for i := range wantTable {
		if gotTable[i] != wantTable[i] {
			t.Errorf("%s search-quality row %d does not match %s; run `make bench-quality-write` and copy the table\n want: %s\n  got: %s", readmePath, i+1, qualityReportPath, wantTable[i], gotTable[i])
		}
	}
}

// Defends the link itself: the Performance section must link the quality
// report and the page that says how to add a query and how to rebaseline, and
// both files must exist, so a report that was never committed, or a link to a
// page that was never written, fails here instead of 404-ing a reader.
func TestReadmeQualitySectionLinksTheReportAndDocs(t *testing.T) {
	readme, err := os.ReadFile(readmePath)
	if err != nil {
		t.Fatalf("read %s: %v", readmePath, err)
	}
	section := sectionBody(t, string(readme), "## Performance")
	if !strings.Contains(section, "### Search quality") {
		t.Fatalf("%s Performance section has no ### Search quality subsection", readmePath)
	}
	for _, target := range []string{"benchmarks/results-quality.md", "docs/benchmarks-quality.md"} {
		if !strings.Contains(section, "]("+target+")") {
			t.Errorf("%s ### Search quality does not link %s", readmePath, target)
		}
		if _, err := os.Stat(filepath.Join("..", target)); err != nil {
			t.Errorf("%s ### Search quality links %s, which does not exist: %v", readmePath, target, err)
		}
	}
}

// Defends sectionBody when the heading is the first line of the document. The
// body must start after the marker, exactly as it does when other content
// precedes the heading; start=-1 used to leave the marker's trailing newline in
// both bodies, so a one-byte slice shift stayed green. The exact body assertion
// is what reddens a shift that moves both cases together.
func TestSectionBodyFirstLineHeadingMatchesALaterHeading(t *testing.T) {
	const body = "| case | value |\n| first line | 1 |\n"
	first := sectionBody(t, "# Performance\n"+body, "# Performance")
	later := sectionBody(t, "intro\n\n# Performance\n"+body, "# Performance")
	if first != later {
		t.Fatalf("first-line heading body %q, later-heading body %q; want the same", first, later)
	}
	if first != body {
		t.Fatalf("first-line heading body %q, want exactly %q", first, body)
	}
}

// Defends the demo embed: the GIF is a file in the repo linked by relative
// path, so the README shows a real session from a checkout and never points at
// a hosted recording.
func TestReadmeDemoEmbedsTheCommittedGIF(t *testing.T) {
	readme, err := os.ReadFile(readmePath)
	if err != nil {
		t.Fatalf("read %s: %v", readmePath, err)
	}
	demo := sectionBody(t, string(readme), "## Demo")
	for _, want := range []string{"](docs/demo/llm-semantic.gif)", "docs/demo/README.md"} {
		if !strings.Contains(demo, want) {
			t.Errorf("Demo section lacks %q:\n%s", want, demo)
		}
	}
	if strings.Contains(demo, "vhs.charm.sh") {
		t.Errorf("Demo section links a hosted recording:\n%s", demo)
	}
	if _, err := os.Stat(filepath.Join("..", "docs", "demo", "llm-semantic.gif")); err != nil {
		t.Errorf("committed GIF missing: %v", err)
	}
}
