package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// Defends the actual command workflow: select writes a usable frozen file and
// audit reads it, opens both real indexes and emits a complete JSON report.
func TestRunSelectThenAudit(t *testing.T) {
	dir := writeIndex(t, []fixtureChunk{
		{id: "target", path: "target.go", name: "Target", language: "go"},
		{id: "caller", path: "caller.go", name: "Caller", language: "go"},
	}, []semantic.ChunkRef{{ChunkID: "caller", RefType: semantic.RefCalls, RefName: "Target"}}, true)
	corpus := Corpus{Language: "go", RepoURL: "https://example.test/repo", Commit: strings.Repeat("a", 40), Root: "."}
	corpusData, err := marshalJSON(CorpusFile{Version: corpusFileVersion, Corpora: []Corpus{corpus}})
	if err != nil {
		t.Fatal(err)
	}
	corpusPath := filepath.Join(t.TempDir(), "corpora.json")
	if err := os.WriteFile(corpusPath, corpusData, 0o600); err != nil {
		t.Fatal(err)
	}
	queryPath := filepath.Join(t.TempDir(), "queries.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"select", "-old", dir, "-corpora", corpusPath, "-language", "go", "-output", queryPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("select exit %d, stderr: %s", code, stderr.String())
	}
	if _, err := os.Stat(queryPath); err != nil {
		t.Fatalf("select did not write its query set: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"audit", "-old", dir, "-new", dir, "-queries", queryPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("audit exit %d, stderr: %s", code, stderr.String())
	}
	var report Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("audit stdout is not JSON: %v\n%s", err, stdout.String())
	}
	if report.Corpus != corpus || len(report.Languages) != 1 || len(report.Languages[0].Queries) == 0 {
		t.Errorf("report = %+v, want the corpus and selected queries", report)
	}
	for _, query := range report.Languages[0].Queries {
		if len(query.Lost) != 0 || len(query.Gained) != 0 || len(query.LostCallers) != 0 || len(query.GainedCallers) != 0 {
			t.Errorf("identical index produced a diff for %q: %+v", query.Name, query)
		}
	}
}

// Defends no-edge generation: selection emits no synthetic zero-proof queries
// for a language whose chunker cannot record references.
func TestSelectQuerySetNoEdgeLanguage(t *testing.T) {
	dir := writeIndex(t, []fixtureChunk{{id: "caller", path: "caller.php", name: "Caller", language: "php"}}, nil, false)
	queries, err := selectQuerySet(context.Background(), dir, Corpus{Language: "php", RepoURL: "https://example.test/php", Commit: strings.Repeat("b", 40), Root: "."})
	if err != nil {
		t.Fatal(err)
	}
	if len(queries.Languages) != 1 || len(queries.Languages[0].Queries) != 0 {
		t.Errorf("queries = %+v, want an empty PHP list", queries.Languages)
	}
}

// Defends the no-silent-success rule at the command boundary: malformed
// invocations and missing or empty indexes fail instead of writing empty proof.
func TestRunFailsLoudly(t *testing.T) {
	validDir := writeIndex(t, []fixtureChunk{{id: "chunk", path: "a.go", name: "A", language: "go"}}, nil, false)
	emptyDir := t.TempDir()
	empty, err := semantic.NewSQLiteStorage(filepath.Join(emptyDir, "semantic.db"), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}
	queryData, err := marshalJSON(QuerySet{Version: querySetVersion, Languages: []LanguageQueries{{Language: "go", Queries: []string{"A"}}}})
	if err != nil {
		t.Fatal(err)
	}
	queryPath := filepath.Join(t.TempDir(), "queries.json")
	if err := os.WriteFile(queryPath, queryData, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no command":        {nil, "expected audit or select"},
		"unknown command":   {[]string{"other"}, "unknown command"},
		"incomplete audit":  {[]string{"audit"}, "requires -old"},
		"bad audit flag":    {[]string{"audit", "-nope"}, "flag provided"},
		"missing queries":   {[]string{"audit", "-old", validDir, "-new", validDir, "-queries", "absent.json"}, "absent.json"},
		"missing old DB":    {[]string{"audit", "-old", t.TempDir(), "-new", validDir, "-queries", queryPath}, "semantic.db"},
		"empty old index":   {[]string{"audit", "-old", emptyDir, "-new", validDir, "-queries", queryPath}, "holds no chunks"},
		"incomplete select": {[]string{"select"}, "requires -old"},
		"unknown corpus": {
			[]string{"select", "-old", validDir, "-corpora", queryPath, "-language", "go", "-output", "-"},
			"no corpus for language",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(tc.args, &stdout, &stderr); code == 0 {
				t.Errorf("exit 0, stdout: %s", stdout.String())
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tc.want)
			}
		})
	}
}
