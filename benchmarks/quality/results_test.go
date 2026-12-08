package quality

import (
	"bytes"
	"strings"
	"testing"
)

// twoCountResults records two modes that scored different query counts, so a
// header that took its count from map order would change between renders.
func twoCountResults() *Results {
	return &Results{
		Model:        "test-model",
		Dimensions:   8,
		CorpusCommit: "abc123",
		Modes: map[Mode]*Report{
			ModeLexical: {Overall: Metrics{Queries: 40}},
			ModeHybrid:  {Overall: Metrics{Queries: 45}},
		},
	}
}

// Defends the report header against taking its query count from map order:
// with two modes of different counts it printed whichever the map yielded
// first, so the committed report could change on a re-render of the same JSON.
// Go randomises map iteration, so repeated renders catch a map-order source.
func TestRenderReportQueriesComeFromTheFirstModeThatRan(t *testing.T) {
	r := twoCountResults()
	for i := 0; i < 64; i++ {
		report, err := RenderReport(r)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(report, "- **Queries:** 40 queries\n") {
			t.Fatalf("render %d: header does not take the count from lexical, the first mode in AllModes that ran:\n%s", i, report)
		}
	}
}

// Defends the summary line against the same map-order count as the report.
func TestWriteSummaryQueriesComeFromTheFirstModeThatRan(t *testing.T) {
	r := twoCountResults()
	for i := 0; i < 64; i++ {
		var b bytes.Buffer
		if err := WriteSummary(&b, r); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(b.String(), ", 40 queries\n") {
			t.Fatalf("summary %d: does not take the count from lexical, the first mode in AllModes that ran:\n%s", i, b.String())
		}
	}
}

// Defends the report against overstating the lexical row: the runner searches
// each query as one quoted phrase, so lexical finds only chunks containing the
// whole query verbatim, and a reader comparing it with dense must be told.
func TestRenderReportNamesTheLexicalPhraseCaveat(t *testing.T) {
	report, err := RenderReport(twoCountResults())
	if err != nil {
		t.Fatal(err)
	}
	header, _, _ := strings.Cut(report, "| Mode |")
	if !strings.Contains(header, "one quoted phrase") {
		t.Fatalf("report header does not say lexical searches the whole query as one phrase:\n%s", header)
	}
}
