package commands

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/samestrin/llm-semantic-axi/v2/pkg/output"
)

const (
	symTargetA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	symCallerA = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	symSharedA = "1111111111111111111111111111111111111111111111111111111111111111"
	symSharedB = "2222222222222222222222222222222222222222222222222222222222222222"
	symFirst   = "3333333333333333333333333333333333333333333333333333333333333333"
	symSecond  = "4444444444444444444444444444444444444444444444444444444444444444"
	symFanoutA = "5555555555555555555555555555555555555555555555555555555555555555"
	symFanoutB = "6666666666666666666666666666666666666666666666666666666666666666"
	symQuietGo = "7777777777777777777777777777777777777777777777777777777777777777"
	symQuietSh = "8888888888888888888888888888888888888888888888888888888888888888"
	unknownSym = "0000000000000000000000000000000000000000000000000000000000000000"
)

// symStorage seeds unique symbols for name/sym equivalence and same-named
// symbols for proving that a bare name keeps every match while a sym selects one.
func symStorage(t *testing.T) semantic.RefStorage {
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
	chunks := []semantic.Chunk{
		{ID: "target-a", FilePath: "target.go", Type: semantic.ChunkFunction, Name: "Target", Sym: symTargetA, Content: "x", StartLine: 1, EndLine: 2, Language: "go"},
		{ID: "caller-a", FilePath: "caller.go", Type: semantic.ChunkFunction, Name: "Caller", Sym: symCallerA, Content: "x", StartLine: 3, EndLine: 5, Language: "go"},
		{ID: "shared-a", FilePath: "shared-a.go", Type: semantic.ChunkFunction, Name: "Shared", Sym: symSharedA, Content: "x", StartLine: 1, EndLine: 2, Language: "go"},
		{ID: "shared-b", FilePath: "shared-b.go", Type: semantic.ChunkFunction, Name: "Shared", Sym: symSharedB, Content: "x", StartLine: 1, EndLine: 2, Language: "go"},
		{ID: "first", FilePath: "first.go", Type: semantic.ChunkFunction, Name: "First", Sym: symFirst, Content: "x", StartLine: 3, EndLine: 5, Language: "go"},
		{ID: "second", FilePath: "second.go", Type: semantic.ChunkFunction, Name: "Second", Sym: symSecond, Content: "x", StartLine: 3, EndLine: 5, Language: "go"},
		{ID: "fanout-a", FilePath: "fanout-a.go", Type: semantic.ChunkFunction, Name: "Fanout", Sym: symFanoutA, Content: "x", StartLine: 3, EndLine: 5, Language: "go"},
		{ID: "fanout-b", FilePath: "fanout-b.go", Type: semantic.ChunkFunction, Name: "Fanout", Sym: symFanoutB, Content: "x", StartLine: 3, EndLine: 5, Language: "go"},
		{ID: "quiet-go", FilePath: "quiet.go", Type: semantic.ChunkFunction, Name: "Quiet", Sym: symQuietGo, Content: "x", StartLine: 1, EndLine: 2, Language: "go"},
		{ID: "quiet-sh", FilePath: "quiet.sh", Type: semantic.ChunkFunction, Name: "Quiet", Sym: symQuietSh, Content: "x", StartLine: 1, EndLine: 2, Language: "sh"},
	}
	for _, chunk := range chunks {
		if err := storage.Create(ctx, chunk, []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("Create %s: %v", chunk.ID, err)
		}
	}
	if err := storage.StoreRefs(ctx, []semantic.ChunkRef{
		{ChunkID: "caller-a", RefType: semantic.RefCalls, RefName: "Target", RefTargetID: "target-a"},
		{ChunkID: "caller-a", RefType: semantic.RefCalls, RefName: "fmt.Println"},
		{ChunkID: "first", RefType: semantic.RefCalls, RefName: "Shared", RefTargetID: "shared-a"},
		{ChunkID: "first", RefType: semantic.RefCalls, RefName: "Shared", RefTargetID: "shared-b"},
		{ChunkID: "second", RefType: semantic.RefCalls, RefName: "Shared", RefTargetID: "shared-b"},
		{ChunkID: "fanout-a", RefType: semantic.RefUsesType, RefName: "Shared", RefTargetID: "shared-a"},
		{ChunkID: "fanout-b", RefType: semantic.RefUsesType, RefName: "Shared", RefTargetID: "shared-b"},
	}); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}
	return storage
}

func symCallers(t *testing.T, rs semantic.RefStorage, symbol string, jsonOutput, minOutput, full bool) string {
	t.Helper()
	var out bytes.Buffer
	if err := writeCallersWith(context.Background(), &out, io.Discard, rs, symbol, jsonOutput, minOutput, full, true); err != nil {
		t.Fatalf("writeCallersWith(%s): %v", symbol, err)
	}
	return out.String()
}

func symRefs(t *testing.T, rs semantic.RefStorage, symbol string, jsonOutput, minOutput, full bool) string {
	t.Helper()
	var out bytes.Buffer
	if err := writeRefs(context.Background(), &out, io.Discard, rs, symbol, jsonOutput, minOutput, full); err != nil {
		t.Fatalf("writeRefs(%s): %v", symbol, err)
	}
	return out.String()
}

func structuredRows(t *testing.T, out, key string) []map[string]any {
	t.Helper()
	var payload map[string]any
	decodeJSON(t, out, &payload)
	rows, ok := payload[key].([]any)
	if !ok {
		t.Fatalf("%s is not a row list: %v\n%s", key, payload[key], out)
	}
	result := make([]map[string]any, len(rows))
	for i, row := range rows {
		result[i] = row.(map[string]any)
	}
	return result
}

// messageLine returns the one top-level message line of a TOON answer.
func messageLine(t *testing.T, out string) string {
	t.Helper()
	var found []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "message: ") {
			found = append(found, line)
		}
	}
	if len(found) != 1 {
		t.Fatalf("output has %d message lines, want 1:\n%s", len(found), out)
	}
	return found[0]
}

// TestSymLookupMatchesUniqueNameRows defends the chain from a search result to
// callers/refs: for a unique symbol, its stable ID returns exactly the name form's rows.
func TestSymLookupMatchesUniqueNameRows(t *testing.T) {
	withPlain(t)
	rs := symStorage(t)
	for _, tc := range []struct {
		name, key, symbol, sym string
		run                    func(string) string
	}{
		{name: "callers", key: "callers", symbol: "Target", sym: symTargetA, run: func(s string) string {
			return symCallers(t, rs, s, true, false, false)
		}},
		{name: "refs", key: "references", symbol: "Caller", sym: symCallerA, run: func(s string) string {
			return symRefs(t, rs, s, true, false, false)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			byName := structuredRows(t, tc.run(tc.symbol), tc.key)
			bySym := structuredRows(t, tc.run(tc.sym), tc.key)
			if !reflect.DeepEqual(bySym, byName) {
				t.Errorf("sym rows = %v, name rows = %v", bySym, byName)
			}
		})
	}
}

// TestCallersSymKeepsNameMatches defends the whole unique-name equivalence:
// exact-ID lookup changes the resolved target, not the receiver-based by_name
// matches associated with that target's name.
func TestCallersSymKeepsNameMatches(t *testing.T) {
	withPlain(t)
	rs := byNameStorage(t)
	byName := callersOut(t, rs, "Save", true, false, false, false)
	bySym := callersOut(t, rs, symTargetA, true, false, false, false)
	for _, key := range []string{"callers", "by_name"} {
		nameRows := structuredRows(t, byName, key)
		symRows := structuredRows(t, bySym, key)
		if !reflect.DeepEqual(symRows, nameRows) {
			t.Errorf("%s by sym = %v, by name = %v", key, symRows, nameRows)
		}
	}
}

// TestSymLookupSelectsOneOfSeveralSameNamedSymbols defends exact-ID lookup:
// neither callers nor refs may fall back to merging every chunk with the name.
func TestSymLookupSelectsOneOfSeveralSameNamedSymbols(t *testing.T) {
	withPlain(t)
	rs := symStorage(t)
	callers := structuredRows(t, symCallers(t, rs, symSharedA, true, false, false), "callers")
	if len(callers) != 1 || callers[0]["name"] != "First" || callers[0]["sym"] != symFirst {
		t.Errorf("callers by shared-a sym = %v, want only First with its caller sym", callers)
	}
	refs := structuredRows(t, symRefs(t, rs, symFanoutA, true, false, false), "references")
	if len(refs) != 1 || refs[0]["sym"] != symSharedA {
		t.Errorf("refs by fanout-a sym = %v, want only the shared-a target", refs)
	}
}

// TestBareNameReturnsEveryMatchWithCallerAndTargetSyms defends multi-match name
// behavior and the direction of sym: caller rows identify callers; resolved refs
// rows identify targets, while an external reference has no sym.
func TestBareNameReturnsEveryMatchWithCallerAndTargetSyms(t *testing.T) {
	withPlain(t)
	rs := symStorage(t)
	callers := structuredRows(t, symCallers(t, rs, "Shared", true, false, false), "callers")
	callerSyms := map[string]any{}
	for _, row := range callers {
		callerSyms[row["file"].(string)] = row["sym"]
	}
	wantCallers := map[string]any{
		"first.go":  symFirst,
		"second.go": symSecond,
	}
	if !reflect.DeepEqual(callerSyms, wantCallers) {
		t.Errorf("callers by bare Shared = %v, want every caller with its own sym %v", callers, wantCallers)
	}

	refs := structuredRows(t, symRefs(t, rs, "Fanout", true, false, false), "references")
	if len(refs) != 2 || refs[0]["sym"] != symSharedA || refs[1]["sym"] != symSharedB {
		t.Errorf("refs by bare Fanout = %v, want both targets with their own syms", refs)
	}

	unique := structuredRows(t, symRefs(t, rs, "Caller", true, false, false), "references")
	if len(unique) != 2 {
		t.Fatalf("refs by Caller = %v, want external fmt.Println and resolved Target", unique)
	}
	byRef := map[string]map[string]any{}
	for _, row := range unique {
		byRef[row["ref"].(string)] = row
	}
	if _, present := byRef["fmt.Println"]["sym"]; present {
		t.Errorf("external ref carries a sym: %v", byRef["fmt.Println"])
	}
	if byRef["Target"]["sym"] != symTargetA {
		t.Errorf("resolved ref sym = %v, want target sym %s", byRef["Target"]["sym"], symTargetA)
	}
}

// TestCallersCountsOneCallerAcrossSameNamedTargets defends the caller count:
// target identity is absent from the row, so one function calling two distinct
// chunks named Shared must remain one visible caller, not two identical rows.
func TestCallersCountsOneCallerAcrossSameNamedTargets(t *testing.T) {
	withPlain(t)
	rs := symStorage(t)
	callers := structuredRows(t, symCallers(t, rs, "Shared", true, false, false), "callers")
	if len(callers) != 2 {
		t.Fatalf("callers = %v, want only First and Second", callers)
	}
	var payload struct {
		Count int `json:"count"`
	}
	decodeJSON(t, symCallers(t, rs, "Shared", true, false, false), &payload)
	if payload.Count != 2 {
		t.Errorf("caller count = %d, want 2 distinct callers", payload.Count)
	}
	for _, row := range callers {
		if row["name"] == "First" && row["sym"] != symFirst {
			t.Errorf("First row = %v, want its caller sym", row)
		}
	}
}

// TestSymZeroDiagnosisIgnoresSameNamedChunks defends exact-symbol empty answers:
// shell has no edge support while Go does, and neither answer may borrow the
// other language's status or caveat. The message names the queried stable ID at
// each mention; the symbol field always carries it, so the whole output cannot
// show that.
func TestSymZeroDiagnosisIgnoresSameNamedChunks(t *testing.T) {
	withAXI(t)
	rs := symStorage(t)
	for _, tc := range []struct {
		name, sym, status, absent string
		mentions                  int
	}{
		{name: "go", sym: symQuietGo, status: zeroNoneRecorded, absent: "sh", mentions: 1},
		{name: "sh", sym: symQuietSh, status: zeroNotIndexedForEdges, absent: "go", mentions: 2},
	} {
		for _, command := range []string{"callers", "refs"} {
			t.Run(command+" "+tc.name, func(t *testing.T) {
				var out string
				if command == "callers" {
					out = symCallers(t, rs, tc.sym, false, false, false)
				} else {
					out = symRefs(t, rs, tc.sym, false, false, false)
				}
				if !strings.Contains(out, "status: "+tc.status+"\n") {
					t.Errorf("status is not %s:\n%s", tc.status, out)
				}
				if got := strings.Count(messageLine(t, out), tc.sym); got != tc.mentions {
					t.Errorf("message names the queried sym %d times, want %d:\n%s", got, tc.mentions, out)
				}
				if strings.Contains(out, "its "+tc.absent+" chunks") || strings.Contains(out, "as "+tc.absent+",") {
					t.Errorf("message borrows same-named %s chunks:\n%s", tc.absent, out)
				}
			})
		}
	}
}

// TestHashShapedNonHexNameUsesNameLookup defends the fallback for a legal
// 64-character symbol name that is not hexadecimal: it is a name, never an
// unknown stable ID, for both callers and refs.
func TestHashShapedNonHexNameUsesNameLookup(t *testing.T) {
	withPlain(t)
	rs := symStorage(t)
	const hashShapedName = "gggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggg"
	ctx := context.Background()
	for _, chunk := range []semantic.Chunk{
		{ID: "hash-name-target", FilePath: "hash.go", Type: semantic.ChunkFunction, Name: hashShapedName, Sym: "9999999999999999999999999999999999999999999999999999999999999999", Language: "go"},
		{ID: "hash-name-caller", FilePath: "hash.go", Type: semantic.ChunkFunction, Name: "HashNameCaller", Sym: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Language: "go"},
	} {
		if err := rs.(*semantic.SQLiteStorage).Create(ctx, chunk, []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("Create %s: %v", chunk.ID, err)
		}
	}
	if err := rs.StoreRefs(ctx, []semantic.ChunkRef{{ChunkID: "hash-name-caller", RefType: semantic.RefCalls, RefName: hashShapedName, RefTargetID: "hash-name-target"}}); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}
	if rows := structuredRows(t, symCallers(t, rs, hashShapedName, true, false, false), "callers"); len(rows) != 1 || rows[0]["name"] != "HashNameCaller" {
		t.Errorf("callers of non-hex 64-character name = %v, want HashNameCaller", rows)
	}
	if rows := structuredRows(t, symRefs(t, rs, hashShapedName, true, false, false), "references"); len(rows) != 0 {
		t.Errorf("refs of non-hex 64-character name = %v, want its real empty refs answer", rows)
	}
}

type failingSymLookup struct{ semantic.RefStorage }

func (failingSymLookup) GetChunksBySym(context.Context, string) ([]semantic.Chunk, error) {
	return nil, errors.New("symbol lookup unavailable")
}

// TestChunksForSymPropagatesLookupFailure defends the stable-ID read error:
// an unavailable index is not an unknown symbol and must not get not-found help.
func TestChunksForSymPropagatesLookupFailure(t *testing.T) {
	chunks, err := chunksForSym(context.Background(), failingSymLookup{}, symTargetA)
	if err == nil || !strings.Contains(err.Error(), "symbol lookup unavailable") || chunks != nil {
		t.Fatalf("chunksForSym = %v, %v; want no chunks and the storage failure", chunks, err)
	}
}

// TestSymRowsOnlyInJSONAndFullTOON defends the output-width contract: JSON and
// TOON --full carry sym; default TOON and --min keep their existing narrow rows.
func TestSymRowsOnlyInJSONAndFullTOON(t *testing.T) {
	rs := symStorage(t)
	withAXI(t)
	defaultCallers := symCallers(t, rs, "Target", false, false, false)
	if strings.Contains(defaultCallers, "sym:") {
		t.Errorf("default TOON callers carries sym:\n%s", defaultCallers)
	}
	assertFieldSet(t, toonHeaderFields(t, defaultCallers, "callers"), []string{"file", "name", "ref"}, "default callers with stored syms")

	fullCallers := symCallers(t, rs, "Target", false, false, true)
	assertFieldSet(t, toonHeaderFields(t, fullCallers, "callers"), []string{"file", "line", "name", "ref", "sym", "type", "depth"}, "full callers with stored syms")
	if !strings.Contains(fullCallers, symCallerA) {
		t.Errorf("full TOON callers omits caller sym:\n%s", fullCallers)
	}

	defaultRefs := symRefs(t, rs, "Fanout", false, false, false)
	assertFieldSet(t, toonHeaderFields(t, defaultRefs, "references"), []string{"file", "ref", "resolved", "type"}, "default refs with stored syms")
	fullRefs := symRefs(t, rs, "Fanout", false, false, true)
	assertFieldSet(t, toonHeaderFields(t, fullRefs, "references"), []string{"file", "line", "name", "ref", "resolved", "sym", "type"}, "full refs with stored syms")

	minCallers := symCallers(t, rs, "Target", false, true, false)
	minRefs := symRefs(t, rs, "Fanout", false, true, false)
	if strings.Contains(minCallers, "sym:") || strings.Contains(minRefs, "sym:") {
		t.Errorf("TOON --min carries sym:\ncallers:\n%s\nrefs:\n%s", minCallers, minRefs)
	}
}

// TestUnknownSymIsNotFoundWithHelp defends an unknown stable ID from degrading
// into an ordinary empty name result: both commands fail with actionable AXI help.
func TestUnknownSymIsNotFoundWithHelp(t *testing.T) {
	withAXI(t)
	output.SetDefaultAXI(true)
	t.Cleanup(func() { output.SetDefaultAXI(false) })
	rs := symStorage(t)
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{name: "callers", run: func() error {
			return writeCallersWith(context.Background(), io.Discard, io.Discard, rs, unknownSym, false, false, false, false)
		}},
		{name: "refs", run: func() error {
			return writeRefs(context.Background(), io.Discard, io.Discard, rs, unknownSym, false, false, false)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), "not found") {
				t.Fatalf("unknown sym error = %v, want not found", err)
			}
			var helper output.AXIHelper
			if !errors.As(err, &helper) || len(helper.AXIHelp()) == 0 {
				t.Errorf("unknown sym error has no AXI help: %v", err)
			}
			var rendered bytes.Buffer
			code, renderErr := output.New(false, false, &rendered).PrintError(err)
			if renderErr != nil {
				t.Fatalf("PrintError: %v", renderErr)
			}
			if code != 1 || !strings.Contains(rendered.String(), "error: true") || !strings.Contains(rendered.String(), "help[") {
				t.Errorf("structured unknown-sym error = code %d, output:\n%s", code, rendered.String())
			}
		})
	}
}

// TestSearchAndCodeSearchSurfaceSym defends the search side of the chain in a
// real index: --json and --full expose each chunk's stored sym, while default
// TOON keeps its four-field row and --min stays compact.
func TestSearchAndCodeSearchSurfaceSym(t *testing.T) {
	indexedWorkspace(t)
	run := func(args ...string) string {
		return runRoot(t, append(args, "--api-url", apiURL)...)
	}
	jsonOut := run("search", "authenticate bearer token", "--json", "--top", "3")
	var results []struct {
		Chunk struct {
			Sym string `json:"sym"`
		} `json:"chunk"`
	}
	decodeJSON(t, jsonOut, &results)
	if len(results) == 0 || results[0].Chunk.Sym == "" {
		t.Fatalf("search --json has no stored sym:\n%s", jsonOut)
	}

	defaultOut := run("search", "authenticate bearer token", "--top", "1")
	if strings.Contains(defaultOut, "sym:") {
		t.Errorf("default TOON search carries sym:\n%s", defaultOut)
	}
	fullOut := run("code-search", "authenticate bearer token", "--full", "--top", "1")
	if !strings.Contains(fullOut, "sym:") {
		t.Errorf("code-search --full carries no sym:\n%s", fullOut)
	}
	minOut := run("code-search", "authenticate bearer token", "--min", "--top", "1")
	if strings.Contains(minOut, "sym:") {
		t.Errorf("code-search --min carries sym:\n%s", minOut)
	}
}
