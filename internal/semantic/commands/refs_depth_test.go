package commands

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/samestrin/llm-semantic-axi/v2/pkg/output"
)

func callerWalkStorage(t *testing.T) semantic.RefStorage {
	t.Helper()
	storage, err := semantic.NewSQLiteStorage(t.TempDir()+"/semantic.db", 4)
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	t.Cleanup(func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	})
	ctx := context.Background()
	for _, chunk := range []semantic.Chunk{
		{ID: "walk-target", FilePath: "walk.go", Type: semantic.ChunkFunction, Name: "WalkTarget", StartLine: 1, Language: "go"},
		{ID: "walk-a", FilePath: "walk.go", Type: semantic.ChunkFunction, Name: "WalkA", StartLine: 3, Language: "go"},
		{ID: "walk-b", FilePath: "walk.go", Type: semantic.ChunkFunction, Name: "WalkB", StartLine: 5, Language: "go"},
		{ID: "walk-c", FilePath: "walk.go", Type: semantic.ChunkFunction, Name: "WalkC", StartLine: 7, Language: "go"},
		{ID: "name-match", FilePath: "walk.go", Type: semantic.ChunkFunction, Name: "NameMatch", StartLine: 9, Language: "go"},
		{ID: "name-match-caller", FilePath: "walk.go", Type: semantic.ChunkFunction, Name: "NameMatchCaller", StartLine: 11, Language: "go"},
	} {
		if err := storage.Create(ctx, chunk, []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("Create %s: %v", chunk.ID, err)
		}
	}
	if err := storage.StoreRefs(ctx, []semantic.ChunkRef{
		{ChunkID: "walk-a", RefType: semantic.RefCalls, RefName: "WalkTarget", RefTargetID: "walk-target"},
		{ChunkID: "walk-b", RefType: semantic.RefCalls, RefName: "WalkA", RefTargetID: "walk-a"},
		{ChunkID: "walk-a", RefType: semantic.RefCalls, RefName: "WalkB", RefTargetID: "walk-b"},
		{ChunkID: "walk-c", RefType: semantic.RefCalls, RefName: "WalkB", RefTargetID: "walk-b"},
		{ChunkID: "name-match", RefType: semantic.RefCallsByName, RefName: "WalkTarget", Receiver: "receiver"},
		{ChunkID: "name-match-caller", RefType: semantic.RefCalls, RefName: "NameMatch", RefTargetID: "name-match"},
	}); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}
	return storage
}

func callerWalkOut(t *testing.T, rs semantic.RefStorage, symbol string, depth, limit int, jsonOutput, minOutput, full bool) string {
	t.Helper()
	var out bytes.Buffer
	if err := writeCallersWalk(context.Background(), &out, io.Discard, rs, symbol, jsonOutput, minOutput, full, true, depth, limit); err != nil {
		t.Fatalf("writeCallersWalk(%s, depth %d, limit %d): %v", symbol, depth, limit, err)
	}
	return out.String()
}

func callerWalkNamesAndDepths(t *testing.T, out string) ([]string, []int) {
	t.Helper()
	rows := structuredRows(t, out, "callers")
	names := make([]string, 0, len(rows))
	depths := make([]int, 0, len(rows))
	for _, row := range rows {
		names = append(names, row["name"].(string))
		depths = append(depths, int(row["depth"].(float64)))
	}
	return names, depths
}

// TestCallersWalkTerminatesOnACycle defends the visited set: a→b→a must not
// emit WalkA again or walk forever, and a calls_by_name match is never expanded.
func TestCallersWalkTerminatesOnACycle(t *testing.T) {
	withPlain(t)
	rs := callerWalkStorage(t)
	out := callerWalkOut(t, rs, "WalkTarget", 5, 100, true, false, false)
	names, depths := callerWalkNamesAndDepths(t, out)
	if want := []string{"WalkA", "WalkB", "WalkC"}; !reflect.DeepEqual(names, want) {
		t.Errorf("caller walk = %v, want %v without a repeated cycle node or name match", names, want)
	}
	if want := []int{1, 2, 3}; !reflect.DeepEqual(depths, want) {
		t.Errorf("caller depths = %v, want breadth-first depths %v", depths, want)
	}
	if strings.Contains(out, "NameMatchCaller") {
		t.Errorf("walk expanded a calls_by_name row:\n%s", out)
	}
	var payload struct {
		Count     int  `json:"count"`
		Truncated bool `json:"truncated"`
	}
	decodeJSON(t, out, &payload)
	if payload.Count != 3 || payload.Truncated {
		t.Errorf("count/truncated = %d/%v, want 3/false after the cycle closes:\n%s", payload.Count, payload.Truncated, out)
	}
}

// TestCallersDepthCapReportsDiscoveredWork defends truncation at the cap: C is
// discovered beyond depth 2, while a complete deeper walk is not truncated.
func TestCallersDepthCapReportsDiscoveredWork(t *testing.T) {
	withPlain(t)
	rs := callerWalkStorage(t)
	capped := callerWalkOut(t, rs, "WalkTarget", 2, 100, true, false, false)
	names, depths := callerWalkNamesAndDepths(t, capped)
	if want := []string{"WalkA", "WalkB"}; !reflect.DeepEqual(names, want) {
		t.Errorf("depth-2 callers = %v, want %v", names, want)
	}
	if want := []int{1, 2}; !reflect.DeepEqual(depths, want) {
		t.Errorf("depth-2 depths = %v, want %v", depths, want)
	}
	var payload struct {
		Count     int  `json:"count"`
		Truncated bool `json:"truncated"`
	}
	decodeJSON(t, capped, &payload)
	if payload.Count != 2 || !payload.Truncated {
		t.Errorf("capped count/truncated = %d/%v, want 2/true:\n%s", payload.Count, payload.Truncated, capped)
	}

	complete := callerWalkOut(t, rs, "WalkTarget", 5, 100, true, false, false)
	var completePayload struct {
		Count     int  `json:"count"`
		Truncated bool `json:"truncated"`
	}
	decodeJSON(t, complete, &completePayload)
	if completePayload.Count != 3 || completePayload.Truncated {
		t.Errorf("complete count/truncated = %d/%v, want 3/false:\n%s", completePayload.Count, completePayload.Truncated, complete)
	}
}

// TestCallersLimitBoundsTheWholeWalk defends a global unique-row limit: breadth
// first emits the two depth-1 callers before either depth-2 caller, and total is
// the emitted row count rather than the number discovered.
func TestCallersLimitBoundsTheWholeWalk(t *testing.T) {
	withPlain(t)
	rs := callerWalkStorage(t)
	out := callerWalkOut(t, rs, "WalkTarget", 5, 2, true, false, false)
	names, _ := callerWalkNamesAndDepths(t, out)
	if want := []string{"WalkA", "WalkB"}; !reflect.DeepEqual(names, want) {
		t.Errorf("limited callers = %v, want %v", names, want)
	}
	var payload struct {
		Count     int  `json:"count"`
		Truncated bool `json:"truncated"`
	}
	decodeJSON(t, out, &payload)
	if payload.Count != 2 || !payload.Truncated {
		t.Errorf("limited count/truncated = %d/%v, want 2/true:\n%s", payload.Count, payload.Truncated, out)
	}

	withAXI(t)
	toon := callerWalkOut(t, rs, "WalkTarget", 5, 2, false, false, false)
	if !strings.Contains(toon, "total: 2\n") || !strings.Contains(toon, "truncated: true\n") {
		t.Errorf("limited TOON does not state emitted total and truncation:\n%s", toon)
	}
}

// TestCallersWalkKeepsSameNamedSymbolsApart defends chunk-ID traversal from a
// stable sym: selecting shared-a must not inherit shared-b's callers, even
// though both targets have the same name and one caller calls both.
func TestCallersWalkKeepsSameNamedSymbolsApart(t *testing.T) {
	withPlain(t)
	rs := symStorage(t)
	storage := rs.(*semantic.SQLiteStorage)
	ctx := context.Background()
	for _, chunk := range []semantic.Chunk{
		{ID: "root-a", FilePath: "root-a.go", Type: semantic.ChunkFunction, Name: "RootA", StartLine: 1, Language: "go"},
		{ID: "root-b", FilePath: "root-b.go", Type: semantic.ChunkFunction, Name: "RootB", StartLine: 1, Language: "go"},
	} {
		if err := storage.Create(ctx, chunk, []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("Create %s: %v", chunk.ID, err)
		}
	}
	if err := rs.StoreRefs(ctx, []semantic.ChunkRef{
		{ChunkID: "root-a", RefType: semantic.RefCalls, RefName: "First", RefTargetID: "first"},
		{ChunkID: "root-b", RefType: semantic.RefCalls, RefName: "Second", RefTargetID: "second"},
	}); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}

	selected := callerWalkOut(t, rs, symSharedA, 2, 100, true, false, false)
	names, depths := callerWalkNamesAndDepths(t, selected)
	if want := []string{"First", "RootA"}; !reflect.DeepEqual(names, want) {
		t.Errorf("selected same-named walk = %v, want only %v", names, want)
	}
	if want := []int{1, 2}; !reflect.DeepEqual(depths, want) {
		t.Errorf("selected same-named depths = %v, want %v", depths, want)
	}

	all := callerWalkOut(t, rs, "Shared", 2, 100, true, false, false)
	names, _ = callerWalkNamesAndDepths(t, all)
	if want := []string{"First", "Second", "RootA", "RootB"}; !reflect.DeepEqual(names, want) {
		t.Errorf("bare-name breadth-first walk = %v, want unique rows %v", names, want)
	}
}

// TestCallersDepthOneOutputMatchesGolden defends byte compatibility for plain,
// default TOON and --min at depth 1. New depth and truncation fields must not
// leak into these existing untruncated answers.
func TestCallersDepthOneOutputMatchesGolden(t *testing.T) {
	edges := []callerEdge{{
		RefEdge: semantic.RefEdge{
			ChunkRef:  semantic.ChunkRef{ChunkID: "caller-a", RefType: semantic.RefCalls, RefName: "Target", RefTargetID: "target-a"},
			FilePath:  "caller.go",
			Name:      "Caller",
			StartLine: 3,
		},
		depth: 1,
	}}
	for _, tc := range []struct {
		name string
		axi  bool
		min  bool
		want string
	}{
		{name: "plain", want: "1 caller(s) of Target\n\n  caller.go:3  Caller\n"},
		{name: "toon", axi: true, want: "callers[1]{file,name,ref}:\n  \"caller.go:3\",Caller,Target\nsymbol: Target\ntotal: 1\n"},
		{name: "min", axi: true, min: true, want: "callers[1]{file,line,name}:\n  caller.go,3,Caller\nsymbol: Target\ntotal: 1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.axi {
				withAXI(t)
			} else {
				withPlain(t)
			}
			var out bytes.Buffer
			if err := formatCallersWalk(&out, io.Discard, "Target", edges, nil, nil, nil, false, tc.min, false, 1, false); err != nil {
				t.Fatalf("formatCallersWalk: %v", err)
			}
			got := out.String()
			if got != tc.want {
				t.Errorf("depth-1 output changed\ngot:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// TestCallersDepthFieldRules defends additive depth fields: default TOON adds
// depth only above depth 1, while --full and --json rows always carry it.
func TestCallersDepthFieldRules(t *testing.T) {
	rs := symStorage(t)
	withAXI(t)
	defaultDeep := callerWalkOut(t, rs, "Target", 2, 100, false, false, false)
	assertFieldSet(t, toonHeaderFields(t, defaultDeep, "callers"), []string{"file", "name", "ref", "depth"}, "deep default callers row")
	minDeep := callerWalkOut(t, rs, "Target", 2, 100, false, true, false)
	assertFieldSet(t, toonHeaderFields(t, minDeep, "callers"), []string{"file", "line", "name", "depth"}, "deep min callers row")
	full := callerWalkOut(t, rs, "Target", 1, 100, false, false, true)
	assertFieldSet(t, toonHeaderFields(t, full, "callers"), []string{"file", "line", "name", "ref", "sym", "type", "depth"}, "depth-1 full callers row")

	withPlain(t)
	jsonOut := callerWalkOut(t, rs, "Target", 1, 100, true, false, false)
	rows := structuredRows(t, jsonOut, "callers")
	if len(rows) != 1 || rows[0]["depth"] != float64(1) {
		t.Errorf("depth-1 JSON rows = %v, want depth 1", rows)
	}

	plain := callerWalkOut(t, callerWalkStorage(t), "WalkTarget", 2, 100, false, false, false)
	for _, want := range []string{"walk.go:3  WalkA  depth 1", "walk.go:5  WalkB  depth 2"} {
		if !strings.Contains(plain, want) {
			t.Errorf("deep plain output lacks %q:\n%s", want, plain)
		}
	}
}

// TestCallersDepthAndLimitFlagsEndToEnd defends the public flag path against a
// real indexed Go call chain: the command emits two breadth-first rows and
// reports the third discovered caller as truncated work.
func TestCallersDepthAndLimitFlagsEndToEnd(t *testing.T) {
	withPlain(t)
	dir := newWorkspace(t)
	useEmbedder(t, newFakeEmbedder(t))
	writeFile(t, filepath.Join(dir, "walk.go"), `package walk

func WalkTarget() {}
func WalkA() { WalkTarget() }
func WalkB() { WalkA() }
func WalkC() { WalkB() }
`)
	runIndexIn(t, ".", indexOpts{skipCalibration: true})

	out := captureStdout(t, func() {
		if _, err := executeCommand(t, RootCmd(), "callers", "WalkTarget", "--depth", "3", "--limit", "2", "--json", "--resolved-only"); err != nil {
			t.Fatalf("callers --depth --limit: %v", err)
		}
	})
	names, depths := callerWalkNamesAndDepths(t, out)
	if want := []string{"WalkA", "WalkB"}; !reflect.DeepEqual(names, want) {
		t.Errorf("CLI callers = %v, want %v", names, want)
	}
	if want := []int{1, 2}; !reflect.DeepEqual(depths, want) {
		t.Errorf("CLI depths = %v, want %v", depths, want)
	}
	var payload struct {
		Count     int  `json:"count"`
		Truncated bool `json:"truncated"`
	}
	decodeJSON(t, out, &payload)
	if payload.Count != 2 || !payload.Truncated {
		t.Errorf("CLI count/truncated = %d/%v, want 2/true:\n%s", payload.Count, payload.Truncated, out)
	}
}

// TestCallersWalkFlagDefaultsAndValidation defends the public defaults and
// rejects non-positive limits and depths outside 1..5 before reading an index.
func TestCallersWalkFlagDefaultsAndValidation(t *testing.T) {
	cmd := callersCmd()
	if got, err := cmd.Flags().GetInt("depth"); err != nil || got != 1 {
		t.Errorf("--depth default = %d, %v; want 1", got, err)
	}
	if got, err := cmd.Flags().GetInt("limit"); err != nil || got != 100 {
		t.Errorf("--limit default = %d, %v; want 100", got, err)
	}
	for _, tc := range []struct {
		depth, limit int
		want         string
	}{
		{depth: 0, limit: 100, want: "--depth"},
		{depth: 6, limit: 100, want: "--depth"},
		{depth: 1, limit: 0, want: "--limit"},
		{depth: 1, limit: -1, want: "--limit"},
	} {
		err := writeCallersWalk(context.Background(), io.Discard, io.Discard, nil, "Target", false, false, false, true, tc.depth, tc.limit)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("depth %d limit %d error = %v, want validation naming %s", tc.depth, tc.limit, err, tc.want)
		}
	}

	for _, args := range [][]string{
		{"callers", "Target", "--depth", "0"},
		{"callers", "Target", "--depth", "6"},
		{"callers", "Target", "--limit", "0"},
	} {
		_, err := executeCommand(t, RootCmd(), args...)
		var usage *output.UsageError
		if !errors.As(err, &usage) {
			t.Errorf("%v error = %T %v, want a usage error (exit 2)", args, err, err)
		}
	}
}

func callerWalkFixture(t *testing.T, chunks []semantic.Chunk, refs []semantic.ChunkRef) semantic.RefStorage {
	t.Helper()
	storage, err := semantic.NewSQLiteStorage(t.TempDir()+"/semantic.db", 4)
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	t.Cleanup(func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	})
	ctx := context.Background()
	for _, chunk := range chunks {
		if err := storage.Create(ctx, chunk, []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("Create %s: %v", chunk.ID, err)
		}
	}
	if err := storage.StoreRefs(ctx, refs); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}
	return storage
}

// TestCallersDepthOneDedupesVisibleRowsWithoutMergingChunks defends the legacy
// visible-row shape for same-line overloads while both chunk IDs still expand.
func TestCallersDepthOneDedupesVisibleRowsWithoutMergingChunks(t *testing.T) {
	withPlain(t)
	rs := callerWalkFixture(t, []semantic.Chunk{
		{ID: "target", FilePath: "target.go", Type: semantic.ChunkFunction, Name: "Target", StartLine: 1, Language: "go"},
		{ID: "overload-int", FilePath: "overload.go", Type: semantic.ChunkFunction, Name: "Overload", StartLine: 3, Language: "go"},
		{ID: "overload-string", FilePath: "overload.go", Type: semantic.ChunkFunction, Name: "Overload", StartLine: 3, Language: "go"},
		{ID: "root-int", FilePath: "root-int.go", Type: semantic.ChunkFunction, Name: "RootInt", StartLine: 1, Language: "go"},
		{ID: "root-string", FilePath: "root-string.go", Type: semantic.ChunkFunction, Name: "RootString", StartLine: 1, Language: "go"},
	}, []semantic.ChunkRef{
		{ChunkID: "overload-int", RefType: semantic.RefCalls, RefName: "Target", RefTargetID: "target"},
		{ChunkID: "overload-string", RefType: semantic.RefCalls, RefName: "Target", RefTargetID: "target"},
		{ChunkID: "root-int", RefType: semantic.RefCalls, RefName: "Overload", RefTargetID: "overload-int"},
		{ChunkID: "root-string", RefType: semantic.RefCalls, RefName: "Overload", RefTargetID: "overload-string"},
	})

	direct := callerWalkOut(t, rs, "Target", 1, 100, true, false, false)
	names, _ := callerWalkNamesAndDepths(t, direct)
	if want := []string{"Overload"}; !reflect.DeepEqual(names, want) {
		t.Errorf("depth-1 visible rows = %v, want %v", names, want)
	}
	var payload struct {
		Count     int  `json:"count"`
		Truncated bool `json:"truncated"`
	}
	decodeJSON(t, direct, &payload)
	if payload.Count != 1 || !payload.Truncated {
		t.Errorf("depth-1 count/truncated = %d/%v, want 1/true with deeper roots discovered:\n%s", payload.Count, payload.Truncated, direct)
	}

	deep := callerWalkOut(t, rs, "Target", 2, 3, true, false, false)
	names, depths := callerWalkNamesAndDepths(t, deep)
	got := make(map[string]int, len(names))
	for i, name := range names {
		got[name] = depths[i]
	}
	want := map[string]int{"Overload": 1, "RootInt": 2, "RootString": 2}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("depth-2 rows = %v, want both distinct overload subtrees %v:\n%s", got, want, deep)
	}
	var deepPayload struct {
		Count     int  `json:"count"`
		Truncated bool `json:"truncated"`
	}
	decodeJSON(t, deep, &deepPayload)
	if deepPayload.Count != 3 || deepPayload.Truncated {
		t.Errorf("depth-2 count/truncated = %d/%v, want 3/false:\n%s", deepPayload.Count, deepPayload.Truncated, deep)
	}
}

// TestCallersDepthOneKeepsARootThatCallsItsSibling defends a bare-name query
// whose direct caller is also one of the same-named roots: it remains a row.
func TestCallersDepthOneKeepsARootThatCallsItsSibling(t *testing.T) {
	withPlain(t)
	rs := callerWalkFixture(t, []semantic.Chunk{
		{ID: "dup-a", FilePath: "dup-a.go", Type: semantic.ChunkFunction, Name: "Dup", StartLine: 1, Language: "go"},
		{ID: "dup-b", FilePath: "dup-b.go", Type: semantic.ChunkFunction, Name: "Dup", StartLine: 1, Language: "go"},
		{ID: "other", FilePath: "other.go", Type: semantic.ChunkFunction, Name: "Other", StartLine: 1, Language: "go"},
		{ID: "root", FilePath: "root.go", Type: semantic.ChunkFunction, Name: "Root", StartLine: 1, Language: "go"},
	}, []semantic.ChunkRef{
		{ChunkID: "dup-a", RefType: semantic.RefCalls, RefName: "Dup", RefTargetID: "dup-b"},
		{ChunkID: "other", RefType: semantic.RefCalls, RefName: "Dup", RefTargetID: "dup-b"},
		{ChunkID: "root", RefType: semantic.RefCalls, RefName: "Dup", RefTargetID: "dup-a"},
	})

	out := callerWalkOut(t, rs, "Dup", 1, 100, true, false, false)
	names, _ := callerWalkNamesAndDepths(t, out)
	got := make(map[string]bool, len(names))
	for _, name := range names {
		got[name] = true
	}
	want := map[string]bool{"Dup": true, "Other": true, "Root": true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("same-named direct callers = %v, want %v:\n%s", names, want, out)
	}
	var payload struct {
		Count     int  `json:"count"`
		Truncated bool `json:"truncated"`
	}
	decodeJSON(t, out, &payload)
	if payload.Count != 3 || payload.Truncated {
		t.Errorf("same-named count/truncated = %d/%v, want 3/false:\n%s", payload.Count, payload.Truncated, out)
	}
}
