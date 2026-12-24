package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/samestrin/llm-semantic-axi/v2/pkg/output"
)

const (
	impactRootSym = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1"
	impactASym    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2"
	impactBSym    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa3"
	impactCSym    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa4"
	impactDSym    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa5"
)

func impactStorage(t *testing.T) semantic.RefStorage {
	t.Helper()
	return callerWalkFixture(t, []semantic.Chunk{
		{ID: "impact-target", FilePath: "target.go", Type: semantic.ChunkFunction, Name: "ImpactTarget", Sym: impactRootSym, StartLine: 1, EndLine: 2, Language: "go"},
		{ID: "impact-a", FilePath: "a.go", Type: semantic.ChunkFunction, Name: "ImpactA", Sym: impactASym, StartLine: 3, EndLine: 4, Language: "go"},
		{ID: "impact-b", FilePath: "tests/b_test.go", Type: semantic.ChunkFunction, Name: "ImpactB", Sym: impactBSym, StartLine: 5, EndLine: 6, Language: "go"},
		{ID: "impact-c", FilePath: "c.go", Type: semantic.ChunkFunction, Name: "ImpactC", Sym: impactCSym, StartLine: 7, EndLine: 8, Language: "go"},
		{ID: "impact-d", FilePath: "d.go", Type: semantic.ChunkFunction, Name: "ImpactD", Sym: impactDSym, StartLine: 9, EndLine: 10, Language: "go"},
	}, []semantic.ChunkRef{
		{ChunkID: "impact-a", RefType: semantic.RefCalls, RefName: "ImpactTarget", RefTargetID: "impact-target"},
		{ChunkID: "impact-b", RefType: semantic.RefCalls, RefName: "ImpactTarget", RefTargetID: "impact-target"},
		{ChunkID: "impact-c", RefType: semantic.RefCalls, RefName: "ImpactA", RefTargetID: "impact-a"},
		{ChunkID: "impact-target", RefType: semantic.RefCalls, RefName: "ImpactC", RefTargetID: "impact-c"},
		{ChunkID: "impact-d", RefType: semantic.RefCalls, RefName: "ImpactC", RefTargetID: "impact-c"},
	})
}

func impactOut(t *testing.T, rs semantic.RefStorage, symbol string, depth, limit int, jsonOutput, full, history bool) string {
	t.Helper()
	var out bytes.Buffer
	if err := writeImpact(context.Background(), &out, io.Discard, rs, symbol, depth, limit, history, jsonOutput, full); err != nil {
		t.Fatalf("writeImpact(%s): %v", symbol, err)
	}
	return out.String()
}

// TestImpactWalkSummaryAndTOONShape defends the breadth-first impact answer:
// unique emitted callers and files per depth, test-file matching, cycle handling,
// the depth-cap truncation signal, and the narrow default TOON rows.
func TestImpactWalkSummaryAndTOONShape(t *testing.T) {
	withAXI(t)
	out := impactOut(t, impactStorage(t), "ImpactTarget", 2, 100, false, false, false)
	assertFieldSet(t, toonHeaderFields(t, out, "roots"), []string{"name", "file", "depth"}, "impact roots")
	assertFieldSet(t, toonHeaderFields(t, out, "callers"), []string{"file", "name", "depth", "ref"}, "impact callers")
	for _, want := range []string{
		"symbol: ImpactTarget\n", "total: 3\n", "truncated: true\n", "stale:\n",
		"by_depth[2]{callers,depth,files,test_files}:\n    2,1,2,1\n    1,2,1,0",
		"files: 3\n  test_files: 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("impact TOON lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ImpactD") || strings.Contains(out, "count:") {
		t.Errorf("impact TOON emitted work beyond the cap or used count:\n%s", out)
	}
}

// TestImpactJSONAndFullRowsCarryStableSymbols defends the additive JSON and
// --full fields on roots and callers while retaining the impact summary schema.
func TestImpactJSONAndFullRowsCarryStableSymbols(t *testing.T) {
	withPlain(t)
	out := impactOut(t, impactStorage(t), impactRootSym, 1, 100, true, false, false)
	var payload struct {
		Symbol    string           `json:"symbol"`
		Roots     []map[string]any `json:"roots"`
		Callers   []map[string]any `json:"callers"`
		Total     int              `json:"total"`
		Truncated bool             `json:"truncated"`
		Status    string           `json:"status"`
	}
	decodeJSON(t, out, &payload)
	if payload.Symbol != impactRootSym || payload.Total != 2 || !payload.Truncated {
		t.Errorf("impact JSON header = %+v, want sym, total 2, truncated at depth 1", payload)
	}
	if len(payload.Roots) != 1 || payload.Roots[0]["name"] != "ImpactTarget" || payload.Roots[0]["file"] != "target.go" || payload.Roots[0]["depth"] != float64(0) || payload.Roots[0]["sym"] != impactRootSym {
		t.Errorf("impact JSON roots = %v", payload.Roots)
	}
	if len(payload.Callers) != 2 {
		t.Fatalf("impact JSON callers = %v", payload.Callers)
	}
	for _, key := range []string{"file", "line", "name", "depth", "ref", "type", "sym"} {
		if _, ok := payload.Callers[0][key]; !ok {
			t.Errorf("impact JSON caller lacks %s: %v", key, payload.Callers[0])
		}
	}

	withAXI(t)
	full := impactOut(t, impactStorage(t), "ImpactTarget", 1, 100, false, true, false)
	assertFieldSet(t, toonHeaderFields(t, full, "roots"), []string{"name", "file", "depth", "sym"}, "full impact roots")
	assertFieldSet(t, toonHeaderFields(t, full, "callers"), []string{"file", "line", "name", "depth", "ref", "type", "sym"}, "full impact callers")
}

// TestImpactNameSelectsEveryRootAndSymSelectsOne defends stable-ID selection:
// a bare name returns every indexed root, while a sym does not merge its siblings.
func TestImpactNameSelectsEveryRootAndSymSelectsOne(t *testing.T) {
	withPlain(t)
	rs := symStorage(t)
	byName := structuredRows(t, impactOut(t, rs, "Shared", 1, 100, true, false, false), "roots")
	if len(byName) != 2 {
		t.Fatalf("roots by bare Shared = %v, want both matches", byName)
	}
	bySym := structuredRows(t, impactOut(t, rs, symSharedA, 1, 100, true, false, false), "roots")
	if len(bySym) != 1 || bySym[0]["file"] != "shared-a.go" || bySym[0]["sym"] != symSharedA {
		t.Errorf("roots by shared-a sym = %v", bySym)
	}
	callers := structuredRows(t, impactOut(t, rs, symSharedA, 1, 100, true, false, false), "callers")
	if len(callers) != 1 || callers[0]["name"] != "First" {
		t.Errorf("callers by shared-a sym = %v", callers)
	}
}

// TestImpactEmptyStatesInEveryOutput defends the three distinct empty answers
// in TOON, JSON and text: absent, unsupported for call edges, and none recorded.
func TestImpactEmptyStatesInEveryOutput(t *testing.T) {
	rs := symStorage(t)
	cases := []struct {
		name, symbol, status string
	}{
		{"absent", "AbsentImpactSymbol", zeroSymbolNotIndexed},
		{"unsupported", symQuietSh, zeroNotIndexedForEdges},
		{"none", symQuietGo, zeroNoneRecorded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withAXI(t)
			toon := impactOut(t, rs, tc.symbol, 1, 100, false, false, false)
			if !strings.Contains(toon, "status: "+tc.status+"\n") || !strings.Contains(toon, "message:") {
				t.Errorf("empty impact TOON lacks %s and message:\n%s", tc.status, toon)
			}

			withPlain(t)
			jsonOut := impactOut(t, rs, tc.symbol, 1, 100, true, false, false)
			var payload map[string]any
			decodeJSON(t, jsonOut, &payload)
			if payload["status"] != tc.status || payload["message"] == "" || payload["total"] != float64(0) {
				t.Errorf("empty impact JSON = %v, want %s, message and total 0", payload, tc.status)
			}

			plain := impactOut(t, rs, tc.symbol, 1, 100, false, false, false)
			if !strings.Contains(plain, "Status: "+tc.status) || !strings.Contains(plain, "Roots (") || !strings.Contains(plain, "Callers (0 total") {
				t.Errorf("empty impact text lacks roots, callers and %s:\n%s", tc.status, plain)
			}
		})
	}
}

// TestImpactPlainPrintsRootsRowsAndPerDepthSummary defends the text view's
// parity with structured output rather than reducing it to a caller list.
func TestImpactPlainPrintsRootsRowsAndPerDepthSummary(t *testing.T) {
	withPlain(t)
	out := impactOut(t, impactStorage(t), "ImpactTarget", 2, 100, false, false, false)
	for _, want := range []string{
		"Roots (1)", "target.go  ImpactTarget  depth 0",
		"Depth 1: 2 callers, 2 files, 1 test files",
		"Depth 2: 1 callers, 1 files, 0 test files",
		"Callers (3 total, truncated)", "a.go:3  ImpactA  depth 1", "c.go:7  ImpactC  depth 2",
		"Files: 3 unique, 1 test",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("plain impact lacks %q:\n%s", want, out)
		}
	}
}

// TestImpactCommandRegistrationDefaultsHelpAndValidation defends the public
// command surface and rejects invalid walks before opening an index.
func TestImpactCommandRegistrationDefaultsHelpAndValidation(t *testing.T) {
	cmd := impactCmd()
	for flag, want := range map[string]int{"depth": 1, "limit": 100} {
		if got, err := cmd.Flags().GetInt(flag); err != nil || got != want {
			t.Errorf("--%s default = %d, %v; want %d", flag, got, err, want)
		}
	}
	for _, flag := range []string{"history", "full"} {
		if got, err := cmd.Flags().GetBool(flag); err != nil || got {
			t.Errorf("--%s default = %v, %v; want false", flag, got, err)
		}
	}
	if !findCommand(t, "impact") {
		t.Error("impact is not registered on the root command")
	}
	help, err := executeCommand(t, RootCmd(), "impact", "--help")
	if err != nil || !strings.Contains(help, "impact <symbol|sym>") {
		t.Errorf("impact --help = %v, output:\n%s", err, help)
	}
	for _, args := range [][]string{
		{"impact", "Target", "--depth", "0"},
		{"impact", "Target", "--depth", "6"},
		{"impact", "Target", "--limit", "0"},
	} {
		_, err := executeCommand(t, RootCmd(), args...)
		var usage *output.UsageError
		if !errors.As(err, &usage) {
			t.Errorf("%v error = %T %v, want a usage error", args, err, err)
		}
	}
}

// TestImpactLimitAndCycleAreTheCallersWalk defends reuse of Epic 30's global
// limit and visited set instead of a second walk with different semantics.
func TestImpactLimitAndCycleAreTheCallersWalk(t *testing.T) {
	withPlain(t)
	out := impactOut(t, impactStorage(t), "ImpactTarget", 5, 2, true, false, false)
	rows := structuredRows(t, out, "callers")
	names := []string{rows[0]["name"].(string), rows[1]["name"].(string)}
	if want := []string{"ImpactA", "ImpactB"}; !reflect.DeepEqual(names, want) {
		t.Errorf("limited impact callers = %v, want %v", names, want)
	}
	var payload struct {
		Total     int  `json:"total"`
		Truncated bool `json:"truncated"`
	}
	decodeJSON(t, out, &payload)
	if payload.Total != 2 || !payload.Truncated {
		t.Errorf("limited impact total/truncated = %d/%v", payload.Total, payload.Truncated)
	}

	complete := impactOut(t, impactStorage(t), "ImpactTarget", 5, 100, true, false, false)
	if rows := structuredRows(t, complete, "callers"); len(rows) != 4 {
		t.Errorf("complete cyclic impact walk = %v, want four unique callers", rows)
	}
}

// TestImpactCommandEndToEnd defends the real storage-opening command path over
// an indexed Go call chain, including the summary derived from its emitted rows.
func TestImpactCommandEndToEnd(t *testing.T) {
	withPlain(t)
	dir := newWorkspace(t)
	useEmbedder(t, newFakeEmbedder(t))
	writeFile(t, filepath.Join(dir, "impact.go"), `package impact

func ImpactTarget() {}
func ImpactA() { ImpactTarget() }
func ImpactC() { ImpactA() }
`)
	runIndexIn(t, ".", indexOpts{skipCalibration: true})
	out := captureStdout(t, func() {
		if _, err := executeCommand(t, RootCmd(), "impact", "ImpactTarget", "--depth", "2", "--json"); err != nil {
			t.Fatalf("impact --json: %v", err)
		}
	})
	rows := structuredRows(t, out, "callers")
	if len(rows) != 2 || rows[0]["name"] != "ImpactA" || rows[1]["name"] != "ImpactC" {
		t.Errorf("end-to-end impact callers = %v", rows)
	}
	var payload struct {
		Roots   []map[string]any `json:"roots"`
		Summary struct {
			Files int `json:"files"`
		} `json:"summary"`
		Total int `json:"total"`
	}
	decodeJSON(t, out, &payload)
	if len(payload.Roots) != 1 || payload.Summary.Files != 1 || payload.Total != 2 {
		t.Errorf("end-to-end impact payload = %+v", payload)
	}
}

func TestImpactJSONHasNoLegacyCount(t *testing.T) {
	withPlain(t)
	out := impactOut(t, impactStorage(t), "ImpactTarget", 1, 100, true, false, false)
	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatal(err)
	}
	if _, exists := payload["count"]; exists {
		t.Errorf("impact JSON has legacy count instead of only total: %v", payload)
	}
}

// TestImpactHistoryFailsClosedUntilImplemented defends the repository's core
// success contract: neither the writer nor the public CLI may print an impact
// answer and exit 0 when the requested history was not produced.
func TestImpactHistoryFailsClosedUntilImplemented(t *testing.T) {
	withPlain(t)
	var out bytes.Buffer
	err := writeImpact(context.Background(), &out, io.Discard, nil, "Target", 1, 100, true, false, false)
	if err == nil || !strings.Contains(err.Error(), "impact --history is not implemented yet") {
		t.Errorf("writeImpact history error = %v, want the explicit not-implemented error", err)
	}
	if out.Len() != 0 {
		t.Errorf("writeImpact history wrote a payload despite failing: %q", out.String())
	}

	cliOut, err := executeCommand(t, RootCmd(), "impact", "Target", "--history")
	if err == nil || !strings.Contains(err.Error(), "impact --history is not implemented yet") {
		t.Errorf("impact --history error = %v, want a non-zero not-implemented failure", err)
	}
	if cliOut != "" {
		t.Errorf("impact --history wrote output despite failing: %q", cliOut)
	}
}
