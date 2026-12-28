package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/samestrin/llm-semantic-axi/v2/pkg/output"
)

// TestImpactHistorySelectionOrderDedupeAndCap defends roots-first fixed order,
// caller depth/file/line/sym ordering, deduplication by sym, and omitted counting.
func TestImpactHistorySelectionOrderDedupeAndCap(t *testing.T) {
	chunks := []semantic.Chunk{
		{FilePath: "z.go", Name: "Z", Sym: "z-sym", StartLine: 1, EndLine: 2},
		{FilePath: "a.go", Name: "A10", Sym: "a10-sym", StartLine: 10, EndLine: 11},
		{FilePath: "a.go", Name: "A2", Sym: "a2-sym", StartLine: 2, EndLine: 3},
	}
	edges := make([]callerEdge, 0, 22)
	for i := 19; i >= 0; i-- {
		edges = append(edges, callerEdge{RefEdge: semantic.RefEdge{
			FilePath: fmt.Sprintf("caller-%02d.go", i), Name: fmt.Sprintf("Caller%d", i),
			Sym: fmt.Sprintf("caller-%02d-sym", i), StartLine: i + 1, EndLine: i + 2,
		}, depth: i%2 + 1})
	}
	edges = append(edges,
		callerEdge{RefEdge: semantic.RefEdge{FilePath: "duplicate.go", Name: "Duplicate", Sym: "z-sym", StartLine: 1, EndLine: 2}, depth: 1},
		callerEdge{RefEdge: semantic.RefEdge{FilePath: "duplicate.go", Name: "Duplicate", Sym: "caller-03-sym", StartLine: 1, EndLine: 2}, depth: 1},
	)
	selected, truncated, omitted := impactHistorySymbols(chunks, edges)
	if len(selected) != 20 || !truncated || omitted != 3 {
		t.Fatalf("selection length/truncated/omitted = %d/%v/%d, want 20/true/3", len(selected), truncated, omitted)
	}
	if got := []string{selected[0].Sym, selected[1].Sym, selected[2].Sym}; !reflect.DeepEqual(got, []string{"a2-sym", "a10-sym", "z-sym"}) {
		t.Errorf("root order = %v, want file/line/sym order", got)
	}
	if selected[3].Sym != "caller-00-sym" || selected[4].Sym != "caller-02-sym" {
		t.Errorf("first callers = %+v, want ascending depth then file/line/sym", selected[3:5])
	}
	seen := map[string]bool{}
	for _, symbol := range selected {
		if seen[symbol.Sym] {
			t.Errorf("duplicate sym %q in %+v", symbol.Sym, selected)
		}
		seen[symbol.Sym] = true
	}
}

// TestImpactHistorySuccessInJSONTOONAndPlain defends the common success shape,
// full/json sym identity, fix rendering, and history truncation counts.
func TestImpactHistorySuccessInJSONTOONAndPlain(t *testing.T) {
	stubImpactHistory(t, semantic.Staleness{State: semantic.StalenessFresh}, func(_ context.Context, _ string, symbols []semantic.HistorySymbol) semantic.GitHistory {
		if len(symbols) != 3 || symbols[0].StartLine != 1 || symbols[0].EndLine != 2 || symbols[1].EndLine != 4 || symbols[2].EndLine != 6 {
			t.Errorf("history ranges = %+v, want root and caller definition ranges", symbols)
		}
		return semantic.GitHistory{Status: "ok", Symbols: []semantic.SymbolHistory{
			{Name: "ImpactTarget", File: "target.go", Line: 1, Sym: impactRootSym, Commits: 4, FixCommits: []semantic.FixCommit{{Hash: "abc123", Subject: "Fix target"}}},
			{Name: "ImpactA", File: "a.go", Line: 3, Sym: impactASym, Commits: 2, FixCommits: []semantic.FixCommit{}},
			{Name: "ImpactB", File: "tests/b_test.go", Line: 5, Sym: impactBSym, Commits: 1, FixCommits: []semantic.FixCommit{}},
		}}
	})

	withPlain(t)
	var out bytes.Buffer
	if err := writeImpact(context.Background(), &out, io.Discard, impactStorage(t), "ImpactTarget", 1, 100, true, true, false); err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Callers []map[string]any `json:"callers"`
		Summary map[string]any   `json:"summary"`
		History struct {
			Status    string           `json:"status"`
			Symbols   []map[string]any `json:"symbols"`
			Truncated bool             `json:"truncated"`
			Omitted   int              `json:"omitted"`
		} `json:"history"`
	}
	decodeJSON(t, out.String(), &payload)
	if payload.History.Status != "ok" || len(payload.History.Symbols) != 3 || payload.History.Truncated || payload.History.Omitted != 0 || len(payload.Callers) != 2 || payload.Summary["files"] != float64(2) {
		t.Errorf("impact history JSON = %+v", payload)
	}
	if payload.History.Symbols[0]["sym"] != impactRootSym || payload.History.Symbols[0]["commits"] != float64(4) {
		t.Errorf("JSON history symbol = %+v, want sym and commit count", payload.History.Symbols[0])
	}

	withAXI(t)
	out.Reset()
	if err := writeImpact(context.Background(), &out, io.Discard, impactStorage(t), "ImpactTarget", 1, 100, true, false, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "history:\n") || !strings.Contains(out.String(), "omitted: 0") || !strings.Contains(out.String(), "truncated: false") || strings.Contains(out.String(), impactRootSym) {
		t.Errorf("default TOON history =\n%s", out.String())
	}
	out.Reset()
	if err := writeImpact(context.Background(), &out, io.Discard, impactStorage(t), "ImpactTarget", 1, 100, true, false, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), impactRootSym) {
		t.Errorf("full TOON history lacks sym:\n%s", out.String())
	}

	withPlain(t)
	out.Reset()
	if err := writeImpact(context.Background(), &out, io.Discard, impactStorage(t), "ImpactTarget", 1, 100, true, false, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"target.go:1 ImpactTarget: 4 commits, fixes: abc123 Fix target\n",
		"a.go:3 ImpactA: 2 commits, fixes: none\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("plain history lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := writeImpactHistory(&out, &semantic.GitHistory{Status: "ok", Truncated: true, Omitted: 2}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "History: truncated, omitted 2 symbols\n") {
		t.Errorf("plain history truncation = %q", out.String())
	}
}

// TestImpactHistoryUnavailableKeepsImpactAnswer defends exit-0 history statuses
// and proves stale or unmeasurable indexes never invoke the git history collector.
func TestImpactHistoryUnavailableKeepsImpactAnswer(t *testing.T) {
	cases := []struct {
		name  string
		stale semantic.Staleness
		want  string
	}{
		{"stale", semantic.Staleness{State: semantic.StalenessStale}, "stale_index"},
		{"unknown", semantic.Staleness{State: semantic.StalenessUnknown, Reason: semantic.StalenessReasonNoRecord}, "staleness_unknown"},
		{"not git", semantic.Staleness{State: semantic.StalenessUnknown, Reason: semantic.StalenessReasonNotGit}, "not_a_git_repo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubImpactHistory(t, tc.stale, func(context.Context, string, []semantic.HistorySymbol) semantic.GitHistory {
				t.Fatal("git history collector called for an unavailable index")
				return semantic.GitHistory{}
			})
			withPlain(t)
			var out bytes.Buffer
			if err := writeImpact(context.Background(), &out, io.Discard, impactStorage(t), "ImpactTarget", 1, 100, true, true, false); err != nil {
				t.Fatalf("writeImpact: %v", err)
			}
			var payload map[string]any
			decodeJSON(t, out.String(), &payload)
			history, _ := payload["history"].(map[string]any)
			if history["status"] != tc.want || payload["error"] != nil || len(payload["callers"].([]any)) != 2 || payload["summary"] == nil {
				t.Errorf("unavailable history payload = %+v, want %s with intact impact answer", payload, tc.want)
			}
		})
	}
}

// TestImpactHistoryCombinesDeadlineAndCapOmissions defends partial timeout
// results at the command layer: collector omissions add to the 20-symbol cap,
// and either the collector or the cap can mark the history truncated.
func TestImpactHistoryCombinesDeadlineAndCapOmissions(t *testing.T) {
	for _, tc := range []struct {
		name        string
		roots       int
		wantOmitted int
	}{
		{name: "deadline and cap", roots: 22, wantOmitted: 5},
		{name: "deadline only", roots: 1, wantOmitted: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunks := make([]semantic.Chunk, tc.roots)
			for i := range chunks {
				chunks[i] = semantic.Chunk{Sym: fmt.Sprintf("sym-%02d", i), Name: fmt.Sprintf("Symbol%d", i), FilePath: "target.go", StartLine: i + 1, EndLine: i + 1}
			}
			stubImpactHistory(t, semantic.Staleness{State: semantic.StalenessFresh}, func(_ context.Context, _ string, symbols []semantic.HistorySymbol) semantic.GitHistory {
				wantSelected := tc.roots
				if wantSelected > 20 {
					wantSelected = 20
				}
				if len(symbols) != wantSelected {
					t.Errorf("selected symbols = %d, want %d", len(symbols), wantSelected)
				}
				return semantic.GitHistory{
					Status: "timeout", Detail: "collection deadline expired",
					Symbols:   []semantic.SymbolHistory{{Name: "Complete", File: "target.go", Line: 1, Commits: 2}},
					Truncated: true, Omitted: 3,
				}
			})

			got := impactHistory(context.Background(), ".", semantic.Staleness{State: semantic.StalenessFresh}, chunks, nil)
			if got.Status != "timeout" || got.Omitted != tc.wantOmitted || !got.Truncated {
				t.Errorf("history = %+v, want timeout, truncated, and %d omitted", got, tc.wantOmitted)
			}
			if len(got.Symbols) != 1 || got.Symbols[0].Name != "Complete" || got.Symbols[0].Commits != 2 {
				t.Errorf("partial symbols = %+v, want the collector's completed symbol", got.Symbols)
			}
		})
	}
}

// TestImpactHistoryCapThroughWriteImpact defends the 20-symbol cap over a real
// caller walk: which symbols are kept and in what order, and that the answer says
// how many were left out. A dropped count would read as a complete history.
func TestImpactHistoryCapThroughWriteImpact(t *testing.T) {
	chunk := func(id, sym, file, name string, line int) semantic.Chunk {
		return semantic.Chunk{ID: id, Sym: sym, FilePath: file, Name: name, Type: semantic.ChunkFunction, StartLine: line, EndLine: line + 1, Language: "go"}
	}
	calls := func(caller, name, target string) semantic.ChunkRef {
		return semantic.ChunkRef{ChunkID: caller, RefType: semantic.RefCalls, RefName: name, RefTargetID: target}
	}
	// Storage breaks the tie on a.go:2 by chunk ID, the history by sym.
	chunks := []semantic.Chunk{
		chunk("root-z", "sym-root-z", "z.go", "ImpactTarget", 1),
		chunk("root-1", "sym-root-b", "a.go", "ImpactTarget", 2),
		chunk("root-2", "sym-root-a", "a.go", "ImpactTarget", 2),
	}
	want := []string{"sym-root-a", "sym-root-b", "sym-root-z"}
	var refs []semantic.ChunkRef
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("direct-%02d", i)
		chunks = append(chunks, chunk(id, "sym-"+id, fmt.Sprintf("m%02d.go", i), fmt.Sprintf("Direct%02d", i), 1))
		refs = append(refs, calls(id, "ImpactTarget", "root-z"))
		want = append(want, "sym-"+id)
	}
	// Depth-2 files sort before the depth-1 files, and the walk reaches them in
	// reverse, so neither file order alone nor walk order gives the right list.
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("indirect-%02d", i)
		parent := 9 - i%10
		chunks = append(chunks, chunk(id, "sym-"+id, fmt.Sprintf("b%02d.go", i), fmt.Sprintf("Indirect%02d", i), 1))
		refs = append(refs, calls(id, fmt.Sprintf("Direct%02d", parent), fmt.Sprintf("direct-%02d", parent)))
		if len(want) < 20 {
			want = append(want, "sym-"+id)
		}
	}
	rs := callerWalkFixture(t, chunks, refs)
	stubImpactHistory(t, semantic.Staleness{State: semantic.StalenessFresh}, func(_ context.Context, _ string, symbols []semantic.HistorySymbol) semantic.GitHistory {
		history := semantic.GitHistory{Status: "ok"}
		for _, symbol := range symbols {
			history.Symbols = append(history.Symbols, semantic.SymbolHistory{Name: symbol.Name, File: symbol.FilePath, Line: symbol.StartLine, Sym: symbol.Sym, Commits: 1})
		}
		return history
	})

	withPlain(t)
	var payload struct {
		Callers   []map[string]any    `json:"callers"`
		Truncated bool                `json:"truncated"`
		History   semantic.GitHistory `json:"history"`
	}
	decodeJSON(t, impactOut(t, rs, "ImpactTarget", 2, 100, true, false, true), &payload)
	got := make([]string, 0, len(payload.History.Symbols))
	for _, symbol := range payload.History.Symbols {
		got = append(got, symbol.Sym)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("history symbols = %v\nwant %v", got, want)
	}
	if payload.History.Status != "ok" || !payload.History.Truncated || payload.History.Omitted != 5 {
		t.Errorf("history status/truncated/omitted = %s/%v/%d, want ok/true/5", payload.History.Status, payload.History.Truncated, payload.History.Omitted)
	}
	// The cap is on the history only: the walk itself was complete.
	if len(payload.Callers) != 22 || payload.Truncated {
		t.Errorf("callers/truncated = %d/%v, want 22/false", len(payload.Callers), payload.Truncated)
	}

	if out := impactOut(t, rs, "ImpactTarget", 2, 100, false, false, true); !strings.Contains(out, "History: truncated, omitted 5 symbols\n") {
		t.Errorf("plain output lacks the omitted count:\n%s", out)
	}
}

// TestImpactHistoryFailuresReportPayloadAndError defends timeout/git_failed as
// reported command errors in structured and plain output, never as zero counts.
func TestImpactHistoryFailuresReportPayloadAndError(t *testing.T) {
	for _, status := range []string{"timeout", "git_failed"} {
		t.Run(status, func(t *testing.T) {
			stubImpactHistory(t, semantic.Staleness{State: semantic.StalenessFresh}, func(context.Context, string, []semantic.HistorySymbol) semantic.GitHistory {
				return semantic.GitHistory{Status: status, Detail: "forced " + status}
			})
			withPlain(t)
			var out bytes.Buffer
			err := writeImpact(context.Background(), &out, io.Discard, impactStorage(t), "ImpactTarget", 1, 100, true, true, false)
			var reported *output.ReportedError
			if !errors.As(err, &reported) {
				t.Fatalf("error = %T %v, want ReportedError", err, err)
			}
			var payload map[string]any
			decodeJSON(t, out.String(), &payload)
			history, _ := payload["history"].(map[string]any)
			if history["status"] != status || history["detail"] != "forced "+status || payload["error"] != true || payload["message"] == "" || len(payload["callers"].([]any)) != 2 || payload["summary"] == nil {
				t.Errorf("failure payload = %+v", payload)
			}

			out.Reset()
			err = writeImpact(context.Background(), &out, io.Discard, impactStorage(t), "ImpactTarget", 1, 100, true, false, false)
			if !errors.As(err, &reported) || !strings.Contains(out.String(), "History status: "+status) || !strings.HasSuffix(out.String(), "Error: "+err.Error()+"\n") {
				t.Errorf("plain failure = %v, output:\n%s", err, out.String())
			}
		})
	}
}

// TestImpactHistoryCommandEndToEnd defends the real indexed command path over
// a fresh git fixture, including caller ranges and per-symbol commit counts.
func TestImpactHistoryCommandEndToEnd(t *testing.T) {
	withPlain(t)
	dir := newWorkspace(t)
	useEmbedder(t, newFakeEmbedder(t))
	runGit(t, dir, "init")
	writeFile(t, filepath.Join(dir, "impact.go"), `package impact

func ImpactTarget() {}
func ImpactA() { ImpactTarget() }
func ImpactC() { ImpactA() }
`)
	runGit(t, dir, "add", "impact.go")
	runGit(t, dir, "commit", "-m", "Fix initial call chain")
	runIndexIn(t, ".", indexOpts{skipCalibration: true})
	out := captureStdout(t, func() {
		if _, err := executeCommand(t, RootCmd(), "impact", "ImpactTarget", "--depth", "2", "--history", "--json"); err != nil {
			t.Fatalf("impact --history --json: %v", err)
		}
	})
	var payload struct {
		History struct {
			Status  string `json:"status"`
			Symbols []struct {
				Name       string `json:"name"`
				Commits    int    `json:"commits"`
				FixCommits []struct {
					Subject string `json:"subject"`
				} `json:"fix_commits"`
			} `json:"symbols"`
		} `json:"history"`
	}
	decodeJSON(t, out, &payload)
	if payload.History.Status != "ok" || len(payload.History.Symbols) != 3 {
		t.Fatalf("end-to-end history = %+v, want three successful symbols", payload.History)
	}
	for _, symbol := range payload.History.Symbols {
		if symbol.Commits != 1 || len(symbol.FixCommits) != 1 || symbol.FixCommits[0].Subject != "Fix initial call chain" {
			t.Errorf("history for %s = %+v, want one known fix commit", symbol.Name, symbol)
		}
	}
}

// TestImpactHistoryStaleIndexEndToEnd defends the real command over a commit that
// lands after indexing. The stored line ranges then belong to older code, so a
// history read from them would count the wrong lines' commits and report ok.
func TestImpactHistoryStaleIndexEndToEnd(t *testing.T) {
	withPlain(t)
	dir := newWorkspace(t)
	useEmbedder(t, newFakeEmbedder(t))
	runGit(t, dir, "init")
	source := `
func ImpactTarget() {}
func ImpactA() { ImpactTarget() }
`
	writeFile(t, filepath.Join(dir, "impact.go"), "package impact\n"+source)
	runGit(t, dir, "add", "impact.go")
	runGit(t, dir, "commit", "-m", "initial")
	runIndexIn(t, ".", indexOpts{skipCalibration: true})

	// tracedImpact returns the history, the caller count and git's own record of
	// every git command the run started.
	tracedImpact := func(name string) (history semantic.GitHistory, callers int, trace string) {
		t.Helper()
		tracePath := filepath.Join(t.TempDir(), name)
		t.Setenv("GIT_TRACE", tracePath)
		out := captureStdout(t, func() {
			if _, err := executeCommand(t, RootCmd(), "impact", "ImpactTarget", "--history", "--json"); err != nil {
				t.Fatalf("impact --history --json: %v", err)
			}
		})
		t.Setenv("GIT_TRACE", "0")
		var payload struct {
			Callers []map[string]any    `json:"callers"`
			History semantic.GitHistory `json:"history"`
		}
		decodeJSON(t, out, &payload)
		data, err := os.ReadFile(tracePath)
		if err != nil {
			t.Fatalf("read git trace: %v", err)
		}
		return payload.History, len(payload.Callers), string(data)
	}

	// The fresh run proves the trace shows a git log when one runs.
	if history, _, trace := tracedImpact("fresh"); history.Status != "ok" || !strings.Contains(trace, "git log ") {
		t.Fatalf("fresh history status = %q, want ok and a git log in the trace:\n%s", history.Status, trace)
	}

	writeFile(t, filepath.Join(dir, "impact.go"), "package impact\n\nfunc Later() {}\n"+source)
	runGit(t, dir, "add", "impact.go")
	runGit(t, dir, "commit", "-m", "later")

	history, callers, trace := tracedImpact("stale")
	if history.Status != "stale_index" || len(history.Symbols) != 0 {
		t.Errorf("history = %+v, want stale_index and no symbols", history)
	}
	if callers != 1 {
		t.Errorf("callers = %d, want the impact answer kept with its one caller", callers)
	}
	if strings.Contains(trace, "git log ") {
		t.Errorf("git log ran against a stale index:\n%s", trace)
	}
}

// TestImpactHistoryWithoutGit defends the whole command with git absent from PATH:
// the staleness check fails before the history is read, and used to turn a missing
// git into staleness_unknown with exit 0 and no cause.
func TestImpactHistoryWithoutGit(t *testing.T) {
	withPlain(t)
	dir := newWorkspace(t)
	useEmbedder(t, newFakeEmbedder(t))
	runGit(t, dir, "init")
	writeFile(t, filepath.Join(dir, "impact.go"), `package impact

func ImpactTarget() {}
func ImpactA() { ImpactTarget() }
`)
	runGit(t, dir, "add", "impact.go")
	runGit(t, dir, "commit", "-m", "initial")
	runIndexIn(t, ".", indexOpts{skipCalibration: true})
	t.Setenv("PATH", "")

	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"TOON", nil, []string{"status: git_failed", "error: true"}},
		{"json", []string{"--json"}, []string{`"status": "git_failed"`, `"error": true`}},
		{"plain", []string{"--plain"}, []string{"History status: git_failed\n", "History detail: exec: ", "Error: "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			out := captureStdout(t, func() {
				_, err = executeCommand(t, RootCmd(), append([]string{"impact", "ImpactTarget", "--history"}, tc.args...)...)
			})
			var reported *output.ReportedError
			// The error is built from history.detail; the output alone would not prove
			// the cause got there, since the stale object prints it too.
			if !errors.As(err, &reported) || !strings.Contains(err.Error(), "executable file not found") {
				t.Errorf("error = %T %v, want a ReportedError naming the missing executable", err, err)
			}
			for _, want := range append(tc.want, "impact history failed: ", "ImpactA") {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
		})
	}
}

// TestImpactHistoryUsesIndexedRepoRoot defends history identity when the same
// index is queried from another repository or from a subdirectory of its root.
func TestImpactHistoryUsesIndexedRepoRoot(t *testing.T) {
	withPlain(t)
	dir := newWorkspace(t)
	useEmbedder(t, newFakeEmbedder(t))
	runGit(t, dir, "init")
	writeFile(t, filepath.Join(dir, "impact.go"), `package impact

func ImpactTarget() {}
func ImpactA() { ImpactTarget() }
`)
	runGit(t, dir, "add", "impact.go")
	runGit(t, dir, "commit", "-m", "indexed repo commit")
	subdir := filepath.Join(dir, "nested")
	if err := os.MkdirAll(subdir, 0755); err != nil {
		t.Fatal(err)
	}
	runIndexIn(t, ".", indexOpts{skipCalibration: true})
	indexPath := filepath.Join(dir, ".index")

	other := t.TempDir()
	runGit(t, other, "init")
	for i := 0; i < 3; i++ {
		writeFile(t, filepath.Join(other, "impact.go"), fmt.Sprintf(`package impact

func ImpactTarget() { println(%d) }
func ImpactA() { ImpactTarget() }
`, i))
		runGit(t, other, "add", "impact.go")
		runGit(t, other, "commit", "-m", fmt.Sprintf("other repo commit %d", i))
	}
	for _, tc := range []struct {
		name string
		dir  string
	}{{"different repository", other}, {"repository subdirectory", subdir}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(tc.dir)
			out := captureStdout(t, func() {
				if _, err := executeCommand(t, RootCmd(), "impact", "ImpactTarget", "--history", "--json", "--index-dir", indexPath); err != nil {
					t.Fatalf("impact --history from %s: %v", tc.dir, err)
				}
			})
			var payload struct {
				History struct {
					Status  string `json:"status"`
					Symbols []struct {
						Name    string `json:"name"`
						Commits int    `json:"commits"`
					} `json:"symbols"`
				} `json:"history"`
			}
			decodeJSON(t, out, &payload)
			if payload.History.Status != "ok" || len(payload.History.Symbols) != 2 {
				t.Fatalf("history from %s = %+v", tc.dir, payload.History)
			}
			for _, symbol := range payload.History.Symbols {
				if symbol.Commits != 1 {
					t.Errorf("%s history from %s = %d commits, want indexed repo's one", symbol.Name, tc.dir, symbol.Commits)
				}
			}
		})
	}
}

// TestImpactHistoryOffByDefault defends deterministic no-git impact output when
// the history flag is absent.
func TestImpactHistoryOffByDefault(t *testing.T) {
	stubImpactHistory(t, semantic.Staleness{State: semantic.StalenessFresh}, func(context.Context, string, []semantic.HistorySymbol) semantic.GitHistory {
		t.Fatal("history collector called without --history")
		return semantic.GitHistory{}
	})
	withPlain(t)
	var out bytes.Buffer
	if err := writeImpact(context.Background(), &out, io.Discard, impactStorage(t), "ImpactTarget", 1, 100, false, true, false); err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if _, ok := payload["history"]; ok {
		t.Errorf("history present without --history: %+v", payload["history"])
	}
}

func stubImpactHistory(t *testing.T, stale semantic.Staleness, collect func(context.Context, string, []semantic.HistorySymbol) semantic.GitHistory) {
	t.Helper()
	oldStaleness, oldCollect := impactRefStaleness, impactCollectHistory
	impactRefStaleness = func(context.Context, semantic.RefStorage) semantic.Staleness { return stale }
	impactCollectHistory = collect
	t.Cleanup(func() {
		impactRefStaleness, impactCollectHistory = oldStaleness, oldCollect
	})
}
