package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// Defends the zero-byte guard specifically: a database that initializes as an
// empty index must not satisfy this test through the later empty-index error.
func TestOpenIndexRejectsZeroByteDatabase(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "semantic.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	storage, err := openIndex(dir)
	if storage != nil {
		if err := storage.Close(); err != nil {
			t.Error(err)
		}
		t.Fatal("zero-byte database opened successfully")
	}
	if err == nil || !strings.Contains(err.Error(), "not a non-empty regular file") {
		t.Errorf("error = %v, want the zero-byte regular-file guard", err)
	}
}

// Defends the path-validity guards with real stored chunks: empty paths,
// unrooted absolute paths and paths outside the recorded root are all errors,
// never silently normalized into comparable evidence.
func TestAuditRejectsInvalidChunkPaths(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		root string
		want string
	}{
		{name: "empty", path: "", want: "chunk path is empty"},
		{name: "absolute without root", path: "/unrooted/a.go", want: "no recorded root"},
		{name: "escapes root", path: "/outside/a.go", root: "/root/corpus", want: "escapes the indexed root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeIndex(t, []fixtureChunk{{id: "caller", path: tc.path, name: "Caller", language: "go"}}, nil, false)
			if tc.root != "" {
				storage, err := semantic.NewSQLiteStorage(filepath.Join(dir, "semantic.db"), 1)
				if err != nil {
					t.Fatal(err)
				}
				if err := storage.SetLastIndex(context.Background(), semantic.LastIndex{Root: tc.root}); err != nil {
					t.Fatal(err)
				}
				if err := storage.Close(); err != nil {
					t.Fatal(err)
				}
			}
			_, err := runAudit(context.Background(), dir, dir, QuerySet{
				Version: querySetVersion,
				Languages: []LanguageQueries{{
					Language: "go", Queries: []string{"Caller"},
				}},
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// Defends the new-index side of the once-per-index catalog: a bad path in the
// new index alone is still an error, attributed to the new index and query.
func TestAuditRejectsInvalidPathInNewIndexOnly(t *testing.T) {
	oldDir := writeIndex(t, []fixtureChunk{{id: "caller", path: "a.go", name: "Caller", language: "go"}}, nil, false)
	newDir := writeIndex(t, []fixtureChunk{{id: "caller", path: "/unrooted/a.go", name: "Caller", language: "go"}}, nil, false)
	_, err := runAudit(context.Background(), oldDir, newDir, QuerySet{
		Version:   querySetVersion,
		Languages: []LanguageQueries{{Language: "go", Queries: []string{"Caller"}}},
	})
	want := `new go query "Caller": chunk path "/unrooted/a.go" is absolute but the index has no recorded root`
	if err == nil || err.Error() != want {
		t.Errorf("error = %v, want %q", err, want)
	}
}
