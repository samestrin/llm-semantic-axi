package commands

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// These tests defend Epic 28.2 T5. A call through another object, s.store.Save(),
// is stored as a calls_by_name row: a name match, not a resolved call. callers
// lists those matches in their own by_name list, after the resolved callers
// and with a note, so an agent never reads a name match as a proven caller,
// and --resolved-only restores the resolved answer alone.

// byNameStorage seeds a real sqlite index: Direct calls Save and resolves to
// it; Run calls Save through s.store; Flush calls it twice through self.db,
// which is one match, not two; Other calls Load through s.store, which is not
// a match for Save.
func byNameStorage(t *testing.T) semantic.RefStorage {
	t.Helper()
	ctx := context.Background()
	storage, err := semantic.NewSQLiteStorage(filepath.Join(t.TempDir(), "semantic.db"), 4)
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	t.Cleanup(func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	})

	for _, c := range []semantic.Chunk{
		{ID: "save", FilePath: "b.go", Type: semantic.ChunkMethod, Name: "Save", Sym: symTargetA, Content: "x", StartLine: 1, EndLine: 2, Language: "go"},
		{ID: "direct", FilePath: "c.go", Type: semantic.ChunkFunction, Name: "Direct", Sym: symCallerA, Content: "x", StartLine: 3, EndLine: 5, Language: "go"},
		{ID: "run", FilePath: "a.py", Type: semantic.ChunkFunction, Name: "run", Sym: symFirst, Content: "x", StartLine: 10, EndLine: 12, Language: "python"},
		{ID: "flush", FilePath: "d.py", Type: semantic.ChunkMethod, Name: "flush", Sym: symSecond, Content: "x", StartLine: 5, EndLine: 9, Language: "python"},
		{ID: "other", FilePath: "e.py", Type: semantic.ChunkFunction, Name: "other", Sym: symFanoutA, Content: "x", StartLine: 1, EndLine: 2, Language: "python"},
	} {
		if err := storage.Create(ctx, c, []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("Create %s: %v", c.ID, err)
		}
	}
	if err := storage.StoreRefs(ctx, []semantic.ChunkRef{
		{ChunkID: "direct", RefType: semantic.RefCalls, RefName: "Save"},
		{ChunkID: "run", RefType: semantic.RefCallsByName, RefName: "Save", Receiver: "s.store"},
		{ChunkID: "flush", RefType: semantic.RefCallsByName, RefName: "Save", Receiver: "self.db"},
		{ChunkID: "flush", RefType: semantic.RefCallsByName, RefName: "Save", Receiver: "self.db"},
		{ChunkID: "other", RefType: semantic.RefCallsByName, RefName: "Load", Receiver: "s.store"},
	}); err != nil {
		t.Fatalf("StoreRefs: %v", err)
	}
	if err := storage.ResolveRefs(ctx); err != nil {
		t.Fatalf("ResolveRefs: %v", err)
	}
	return storage
}

func callersOut(t *testing.T, rs semantic.RefStorage, symbol string, jsonOutput, minOutput, full, resolvedOnly bool) string {
	t.Helper()
	var buf bytes.Buffer
	if err := writeCallersWith(context.Background(), &buf, io.Discard, rs, symbol, jsonOutput, minOutput, full, resolvedOnly); err != nil {
		t.Fatalf("writeCallersWith: %v", err)
	}
	return buf.String()
}

// TestCallersPlainListsNameMatchesAfterResolved: the plain answer keeps its
// resolved block as it was, then a separate block that says what the rows are,
// each with its receiver; the duplicate call site collapses to one row.
func TestCallersPlainListsNameMatchesAfterResolved(t *testing.T) {
	withPlain(t)
	out := callersOut(t, byNameStorage(t), "Save", false, false, false, false)

	want := "1 caller(s) of Save\n\n" +
		"  c.go:3  Direct\n" +
		"\n2 name match(es) for Save (" + byNameNote + ")\n\n" +
		"  a.py:10  run  receiver s.store\n" +
		"  d.py:5  flush  receiver self.db\n"
	if !strings.HasPrefix(out, want) {
		t.Errorf("plain callers =\n%s\nwant prefix\n%s", out, want)
	}
	if strings.Contains(out, "other") {
		t.Errorf("a receiver call to Load is listed as a match for Save:\n%s", out)
	}
}

// TestCallersJSONAddsByNameKey: --json keeps symbol, count and callers as they
// were (count counts resolved callers only) and adds by_name and note.
func TestCallersJSONAddsByNameKey(t *testing.T) {
	withPlain(t)
	out := callersOut(t, byNameStorage(t), "Save", true, false, false, false)

	var payload struct {
		Symbol  string           `json:"symbol"`
		Count   int              `json:"count"`
		Callers []map[string]any `json:"callers"`
		ByName  []map[string]any `json:"by_name"`
		Note    string           `json:"note"`
	}
	decodeJSON(t, out, &payload)
	if payload.Symbol != "Save" || payload.Count != 1 || len(payload.Callers) != 1 || payload.Callers[0]["name"] != "Direct" {
		t.Errorf("--json resolved part changed: %+v\n%s", payload, out)
	}
	if len(payload.ByName) != 2 {
		t.Fatalf("--json by_name has %d rows, want 2:\n%s", len(payload.ByName), out)
	}
	first := payload.ByName[0]
	if first["file"] != "a.py" || first["line"] != float64(10) || first["name"] != "run" ||
		first["receiver"] != "s.store" || first["type"] != "calls_by_name" || first["sym"] != symFirst {
		t.Errorf("--json by_name row = %v, want a.py line 10 run through s.store, type calls_by_name and the caller's sym", first)
	}
	if payload.Note != byNameNote {
		t.Errorf("--json note = %q, want %q", payload.Note, byNameNote)
	}
}

// TestCallersTOONAddsByNameList: the default TOON row is file as path:line,
// the caller and the receiver; the total still counts resolved callers only,
// so a name match never inflates the caller count.
func TestCallersTOONAddsByNameList(t *testing.T) {
	withAXI(t)
	out := callersOut(t, byNameStorage(t), "Save", false, false, false, false)

	for _, want := range []string{
		"callers[1]{file,name,ref}:\n  \"c.go:3\",Direct,Save\n",
		"by_name[2]{file,name,receiver}:\n  \"a.py:10\",run,s.store\n  \"d.py:5\",flush,self.db\n",
		"note: \"" + byNameNote + "\"\n",
		"total: 1\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("TOON callers lacks %q:\n%s", want, out)
		}
	}

	min := callersOut(t, byNameStorage(t), "Save", false, true, false, false)
	if !strings.Contains(min, "by_name[2]{file,line,name,receiver}:") {
		t.Errorf("TOON --min by_name rows are not file,line,name,receiver:\n%s", min)
	}
	full := callersOut(t, byNameStorage(t), "Save", false, false, true, false)
	if !strings.Contains(full, "by_name[2]{file,line,name,receiver,ref,sym,type}:") {
		t.Errorf("TOON --full by_name rows do not restore ref and type:\n%s", full)
	}
}

// TestCallersNameMatchesWithNoResolvedCaller: with no resolved caller the
// empty-answer message still prints, and the name matches follow it instead
// of being hidden behind it.
func TestCallersNameMatchesWithNoResolvedCaller(t *testing.T) {
	rs := byNameStorage(t)
	if err := rs.DeleteRefsByChunk(context.Background(), "direct"); err != nil {
		t.Fatalf("DeleteRefsByChunk: %v", err)
	}

	withPlain(t)
	out := callersOut(t, rs, "Save", false, false, false, false)
	if !strings.Contains(out, "(0 callers).\n") || !strings.Contains(out, "2 name match(es) for Save") {
		t.Errorf("plain callers with only name matches =\n%s", out)
	}

	withAXI(t)
	toon := callersOut(t, rs, "Save", false, false, false, false)
	if !strings.Contains(toon, "callers[0]") || !strings.Contains(toon, "by_name[2]") || !strings.Contains(toon, "total: 0\n") {
		t.Errorf("TOON callers with only name matches =\n%s", toon)
	}
}

// TestCallersResolvedOnlyHidesNameMatches: --resolved-only gives the resolved
// answer alone in every format, exactly as callers printed before by_name.
func TestCallersResolvedOnlyHidesNameMatches(t *testing.T) {
	rs := byNameStorage(t)
	for _, mode := range []struct {
		name         string
		axi, js, min bool
		full         bool
		wantResolved string
	}{
		{name: "plain", wantResolved: "c.go:3  Direct"},
		{name: "json", js: true, wantResolved: `"name": "Direct"`},
		{name: "toon", axi: true, wantResolved: "Direct,Save"},
		{name: "toon min", axi: true, min: true, wantResolved: "c.go,3,Direct"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			GlobalAXIOutput = mode.axi
			t.Cleanup(func() { GlobalAXIOutput = false })
			out := callersOut(t, rs, "Save", mode.js, mode.min, mode.full, true)
			if !strings.Contains(out, mode.wantResolved) {
				t.Errorf("--resolved-only lost the resolved caller:\n%s", out)
			}
			for _, absent := range []string{"by_name", "name match", "receiver", "s.store", "note"} {
				if strings.Contains(out, absent) {
					t.Errorf("--resolved-only still shows %q:\n%s", absent, out)
				}
			}
		})
	}
}

// failingNameMatches is a RefStorage whose name-match lookup always errors.
type failingNameMatches struct{ semantic.RefStorage }

func (failingNameMatches) GetNameMatchesByName(context.Context, string) ([]semantic.RefEdge, error) {
	return nil, errSentinel
}

var errSentinel = &sentinelError{}

type sentinelError struct{}

func (*sentinelError) Error() string { return "name match lookup failed" }

// TestCallersNameMatchLookupFailureIsAnError: a failed lookup must fail the
// command, not print an answer with by_name silently missing, which reads as
// "no name matches"; --resolved-only never runs the lookup, so it still answers.
func TestCallersNameMatchLookupFailureIsAnError(t *testing.T) {
	withPlain(t)
	rs := failingNameMatches{byNameStorage(t)}
	var buf bytes.Buffer
	err := writeCallersWith(context.Background(), &buf, io.Discard, rs, "Save", false, false, false, false)
	if err == nil || !strings.Contains(err.Error(), "name match lookup failed") {
		t.Errorf("writeCallersWith error = %v, want the lookup failure", err)
	}
	if buf.Len() != 0 {
		t.Errorf("a failed lookup still printed an answer:\n%s", buf.String())
	}

	if out := callersOut(t, rs, "Save", false, false, false, true); !strings.Contains(out, "c.go:3  Direct") {
		t.Errorf("--resolved-only failed on the name-match lookup it should not run:\n%s", out)
	}
}

// TestCallersResolvedFlagRegistered: the CLI exposes --resolved-only.
func TestCallersResolvedFlagRegistered(t *testing.T) {
	if callersCmd().Flags().Lookup("resolved-only") == nil {
		t.Error("callers has no --resolved-only flag")
	}
}

var (
	goldenStamp = regexp.MustCompile(`20\d\d-\d\d-\d\dT\d\d:\d\d:\d\dZ`)
	goldenSym   = regexp.MustCompile(`[0-9a-f]{64}`)
)

func normaliseCallerGolden(s, dir string, toonFull bool) string {
	s = strings.ReplaceAll(s, dir+string(filepath.Separator), "<dir>/")
	s = goldenSym.ReplaceAllString(goldenStamp.ReplaceAllString(s, "<time>"), "<sym>")
	if toonFull {
		s = strings.ReplaceAll(s, `"<sym>"`, "<sym>")
	}
	return s
}

// TestNormaliseCallerGoldenHandlesNumericTOONSym defends the golden comparison
// against valid TOON quoting: a numeric-looking sym is a string and toon-go
// quotes it, while JSON quotes remain part of the expected shape.
func TestNormaliseCallerGoldenHandlesNumericTOONSym(t *testing.T) {
	numericSym := strings.Repeat("7", 64)
	quotedTOON := "1,sample.go,5,Caller,Helper,\"" + numericSym + "\",calls\n"
	if got, want := normaliseCallerGolden(quotedTOON, "", true), "1,sample.go,5,Caller,Helper,<sym>,calls\n"; got != want {
		t.Errorf("numeric TOON sym normalised to %q, want %q", got, want)
	}

	plainSym := strings.Repeat("a", 64)
	plainTOON := "1,sample.go,5,Caller,Helper," + plainSym + ",calls\n"
	if got, want := normaliseCallerGolden(plainTOON, "", true), "1,sample.go,5,Caller,Helper,<sym>,calls\n"; got != want {
		t.Errorf("ordinary TOON sym normalised to %q, want %q", got, want)
	}

	jsonRow := `{"sym":"` + numericSym + `"}`
	if got, want := normaliseCallerGolden(jsonRow, "", false), `{"sym":"<sym>"}`; got != want {
		t.Errorf("JSON sym normalised to %q, want %q", got, want)
	}
}

// TestCallersUnchangedWithoutReceiverCalls pins the answer for an index with
// no receiver calls: it gains no by_name key, block or note. Epic 30 adds the
// caller's sym to JSON and --full, and epic 30 T4 adds depth to those rows; the
// other formats stay byte-identical to their pre-by_name golden output (captured
// from main 968c422).
func TestCallersUnchangedWithoutReceiverCalls(t *testing.T) {
	dir := ""
	golden := map[string]string{
		"plain":     "2 caller(s) of Helper\n\n  <dir>/sample.go:5  Caller\n  <dir>/sample.go:10  Caller2\n\nIndex staleness unknown: the directory is not in a git repository (indexed on <time>), so these results may not match the working tree.\n",
		"json":      "{\n  \"callers\": [\n    {\n      \"depth\": 1,\n      \"file\": \"<dir>/sample.go\",\n      \"line\": 5,\n      \"name\": \"Caller\",\n      \"ref\": \"Helper\",\n      \"sym\": \"<sym>\",\n      \"type\": \"calls\"\n    },\n    {\n      \"depth\": 1,\n      \"file\": \"<dir>/sample.go\",\n      \"line\": 10,\n      \"name\": \"Caller2\",\n      \"ref\": \"Helper\",\n      \"sym\": \"<sym>\",\n      \"type\": \"calls\"\n    }\n  ],\n  \"count\": 2,\n  \"symbol\": \"Helper\"\n}\n",
		"min":       "{\n  \"callers\": [\n    {\n      \"depth\": 1,\n      \"file\": \"<dir>/sample.go\",\n      \"line\": 5,\n      \"name\": \"Caller\"\n    },\n    {\n      \"depth\": 1,\n      \"file\": \"<dir>/sample.go\",\n      \"line\": 10,\n      \"name\": \"Caller2\"\n    }\n  ],\n  \"count\": 2,\n  \"symbol\": \"Helper\"\n}\n",
		"toon":      "callers[2]{file,name,ref}:\n  \"<dir>/sample.go:5\",Caller,Helper\n  \"<dir>/sample.go:10\",Caller2,Helper\nstale:\n  indexed_at: \"<time>\"\n  reason: not_git\n  state: unknown\nsymbol: Helper\ntotal: 2\n",
		"toon min":  "callers[2]{file,line,name}:\n  <dir>/sample.go,5,Caller\n  <dir>/sample.go,10,Caller2\nstale:\n  indexed_at: \"<time>\"\n  reason: not_git\n  state: unknown\nsymbol: Helper\ntotal: 2\n",
		"toon full": "callers[2]{depth,file,line,name,ref,sym,type}:\n  1,<dir>/sample.go,5,Caller,Helper,<sym>,calls\n  1,<dir>/sample.go,10,Caller2,Helper,<sym>,calls\nstale:\n  indexed_at: \"<time>\"\n  reason: not_git\n  state: unknown\nsymbol: Helper\ntotal: 2\n",
	}

	doubleCallWorkspace(t)
	wd, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("Abs: %v", err)
	}
	dir = wd
	for _, mode := range []struct {
		name               string
		axi, js, min, full bool
	}{
		{name: "plain"},
		{name: "json", js: true},
		{name: "min", min: true},
		{name: "toon", axi: true},
		{name: "toon min", axi: true, min: true},
		{name: "toon full", axi: true, full: true},
	} {
		for _, resolvedOnly := range []bool{false, true} {
			GlobalAXIOutput = mode.axi
			out := captureStdout(t, func() {
				if err := runCallersWith(context.Background(), "Helper", mode.js, mode.min, mode.full, resolvedOnly); err != nil {
					t.Fatalf("runCallersWith: %v", err)
				}
			})
			if got := normaliseCallerGolden(out, dir, mode.axi && mode.full); got != golden[mode.name] {
				t.Errorf("%s (resolved-only %v) changed:\n got %q\nwant %q", mode.name, resolvedOnly, got, golden[mode.name])
			}
		}
	}
}
