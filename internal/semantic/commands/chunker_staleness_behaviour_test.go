package commands

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// Epic 49 T5. Before the rebuild an index built by another chunking version holds
// chunks this binary would not produce. Git can find nothing changed, so without
// the version check every search over it read "fresh". The search family still
// returns the old results, but reports stale with reason chunker_changed and names
// `llm-semantic index --force`; index-status shows the rebuild requirement.

// leadingHelp matches a TOON help[] whose first entry, quoted or not, is the rebuild.
var leadingHelp = regexp.MustCompile("(?m)^help\\[\\d+\\]: \"?Run `llm-semantic index --force`")

// mismatchedChunkingVersion is a chunking version this binary does not use.
const mismatchedChunkingVersion = semantic.CurrentChunkingVersion + 1

// recordChunkingVersion rewrites the workspace index's last-index record with
// version, leaving its commit, time and chunks as the index left them.
func recordChunkingVersion(t *testing.T, version int) {
	t.Helper()
	ctx := context.Background()
	storage, err := semantic.NewSQLiteStorage(filepath.Join(".index", "semantic.db"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()
	last, err := storage.GetLastIndex(ctx)
	if err != nil || last == nil {
		t.Fatalf("GetLastIndex() = %v, %v; want the record the index wrote", last, err)
	}
	last.ChunkingVersion = version
	if err := storage.SetLastIndex(ctx, *last); err != nil {
		t.Fatal(err)
	}
}

// TestSearchCommandsReportAChunkerMismatch is the task's "done when": every search
// command, in every output mode, over an index git finds fresh but whose chunking
// version differs, says stale/chunker_changed and names index --force, never fresh.
func TestSearchCommandsReportAChunkerMismatch(t *testing.T) {
	for _, c := range stalenessCommands {
		for _, m := range outputModes {
			t.Run(c.name+"/"+m.name, func(t *testing.T) {
				stalenessWorkspace(t, indexFresh)
				recordChunkingVersion(t, mismatchedChunkingVersion)
				if m.axi {
					withAXI(t)
				}

				stdout, stderr := captureBoth(t, func() {
					if err := c.run(context.Background(), m); err != nil {
						t.Fatalf("%s: %v", c.name, err)
					}
				})

				// The old results are still returned.
				if !strings.Contains(stdout, c.want) {
					t.Errorf("results missing: stdout lacks %q:\n%s", c.want, stdout)
				}

				switch {
				case m.axi:
					for _, w := range []string{
						"state: stale", "reason: chunker_changed", "llm-semantic index --force",
						fmt.Sprintf("indexed_chunking_version: %d", mismatchedChunkingVersion),
						fmt.Sprintf("current_chunking_version: %d", semantic.CurrentChunkingVersion),
					} {
						if !strings.Contains(stdout, w) {
							t.Errorf("--axi lacks %q:\n%s", w, stdout)
						}
					}
					// The rebuild leads help[], where an agent looks for its next step.
					if !leadingHelp.MatchString(stdout) {
						t.Errorf("--axi help[] does not lead with the rebuild:\n%s", stdout)
					}
					if strings.Contains(stdout, "state: fresh") {
						t.Errorf("--axi reports a mismatched index fresh:\n%s", stdout)
					}
					if stderr != "" {
						t.Errorf("--axi wrote to stderr:\n%s", stderr)
					}
				case m.structured:
					assertSchemaUnchanged(t, c, stdout)
					if strings.Contains(stdout, "chunker_changed") || strings.Contains(stdout, "--force") {
						t.Errorf("--json stdout carries the mismatch; it belongs on stderr:\n%s", stdout)
					}
					assertChunkerChangedLine(t, stderr, "stderr")
					if n := strings.Count(strings.TrimRight(stderr, "\n"), "\n"); n != 0 {
						t.Errorf("stderr carries more than one line:\n%s", stderr)
					}
				default:
					assertChunkerChangedLine(t, stdout, "plain stdout")
					if stderr != "" {
						t.Errorf("plain output wrote to stderr:\n%s", stderr)
					}
				}
			})
		}
	}
}

// assertChunkerChangedLine checks the one staleness line says the chunking version
// changed, with both versions, and names the forced rebuild rather than the plain
// `index <path>` a git-stale index is told to run.
func assertChunkerChangedLine(t *testing.T, out, where string) {
	t.Helper()
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "Index is stale") || strings.Contains(l, "Index staleness") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("%s: want one staleness line, got %q in:\n%s", where, lines, out)
	}
	line := lines[0]
	for _, w := range []string{
		"Index is stale",
		"chunking version",
		"llm-semantic index --force",
	} {
		if !strings.Contains(line, w) {
			t.Errorf("%s line lacks %q: %s", where, w, line)
		}
	}
	if !strings.Contains(line, fmt.Sprintf("chunking version %d", mismatchedChunkingVersion)) ||
		!strings.Contains(line, fmt.Sprintf("version %d,", semantic.CurrentChunkingVersion)) {
		t.Errorf("%s line does not name both versions (%d recorded, %d current): %s", where, mismatchedChunkingVersion, semantic.CurrentChunkingVersion, line)
	}
	if strings.Contains(line, "commit behind") || strings.Contains(line, "commits behind") {
		t.Errorf("%s line reports a commit count the mismatch did not measure: %s", where, line)
	}
}

// TestIndexStatusShowsTheRebuildRequirement: index-status over a mismatched index
// says a rebuild is required, with both versions and index --force, in every format.
func TestIndexStatusShowsTheRebuildRequirement(t *testing.T) {
	t.Run("plain", func(t *testing.T) {
		stalenessWorkspace(t, indexFresh)
		recordChunkingVersion(t, mismatchedChunkingVersion)
		out := captureStdout(t, func() {
			if err := runIndexStatus(context.Background(), false); err != nil {
				t.Fatalf("runIndexStatus: %v", err)
			}
		})
		for _, w := range []string{"Rebuild required", "chunking version", "llm-semantic index --force"} {
			if !strings.Contains(out, w) {
				t.Errorf("plain status lacks %q:\n%s", w, out)
			}
		}
	})

	t.Run("json", func(t *testing.T) {
		stalenessWorkspace(t, indexFresh)
		recordChunkingVersion(t, mismatchedChunkingVersion)
		out := captureStdout(t, func() {
			if err := runIndexStatus(context.Background(), true); err != nil {
				t.Fatalf("runIndexStatus: %v", err)
			}
		})
		var payload struct {
			Indexed         bool `json:"indexed"`
			RebuildRequired *struct {
				Reason                 string `json:"reason"`
				IndexedChunkingVersion int    `json:"indexed_chunking_version"`
				CurrentChunkingVersion int    `json:"current_chunking_version"`
				Command                string `json:"command"`
			} `json:"rebuild_required"`
		}
		decodeJSON(t, out, &payload)
		r := payload.RebuildRequired
		if r == nil {
			t.Fatalf("--json carries no rebuild_required:\n%s", out)
		}
		if r.Reason != semantic.StalenessReasonChunkerChanged || r.IndexedChunkingVersion != mismatchedChunkingVersion ||
			r.CurrentChunkingVersion != semantic.CurrentChunkingVersion || r.Command != "llm-semantic index --force" {
			t.Errorf("rebuild_required = %+v", *r)
		}
	})

	t.Run("axi", func(t *testing.T) {
		stalenessWorkspace(t, indexFresh)
		recordChunkingVersion(t, mismatchedChunkingVersion)
		withAXI(t)
		out := captureStdout(t, func() {
			if err := runIndexStatus(context.Background(), false); err != nil {
				t.Fatalf("runIndexStatus: %v", err)
			}
		})
		for _, w := range []string{"rebuild_required", "reason: chunker_changed", "llm-semantic index --force"} {
			if !strings.Contains(out, w) {
				t.Errorf("--axi status lacks %q:\n%s", w, out)
			}
		}
		// The rebuild leads help, and an in-place update is not offered: it would be refused.
		if strings.Contains(out, "index-update") {
			t.Errorf("--axi status offers index-update, which the mismatch refuses:\n%s", out)
		}
	})
}

// TestIndexStatusOfAMatchingIndexRequiresNoRebuild: the key is absent, not empty or
// false, when the versions match, so the existing payload is unchanged.
func TestIndexStatusOfAMatchingIndexRequiresNoRebuild(t *testing.T) {
	stalenessWorkspace(t, indexFresh)
	out := captureStdout(t, func() {
		if err := runIndexStatus(context.Background(), true); err != nil {
			t.Fatalf("runIndexStatus: %v", err)
		}
	})
	var obj map[string]json.RawMessage
	decodeJSON(t, out, &obj)
	if _, ok := obj["rebuild_required"]; ok {
		t.Errorf("a matching index carries rebuild_required:\n%s", out)
	}

	plain := captureStdout(t, func() {
		if err := runIndexStatus(context.Background(), false); err != nil {
			t.Fatalf("runIndexStatus: %v", err)
		}
	})
	if strings.Contains(plain, "Rebuild required") {
		t.Errorf("a matching index says a rebuild is required:\n%s", plain)
	}
}

// TestIndexStatusFailsWhenTheChunkingVersionCannotBeRead: a status that could not
// tell whether a rebuild is required must not report a healthy index.
func TestIndexStatusFailsWhenTheChunkingVersionCannotBeRead(t *testing.T) {
	stalenessWorkspace(t, indexFresh)
	// A record that is not JSON cannot be read.
	db, err := sql.Open("sqlite", filepath.Join(".index", "semantic.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE index_metadata SET value = '{not json' WHERE key = 'last_index'`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	captureStdout(t, func() {
		if err := runIndexStatus(context.Background(), true); err == nil {
			t.Error("runIndexStatus over an unreadable record succeeded, want an error")
		}
	})
}

// TestChunkerChangedFormatsALegacyIndex defends the message every pre-T4 index gets
// once the chunking version moves past 1: TOON says legacy_chunking: true and the
// line says no version was recorded. Today's commands cannot reach it, since the
// current version is still the legacy one, so the formatters are tested directly.
func TestChunkerChangedFormatsALegacyIndex(t *testing.T) {
	s := semantic.Staleness{
		State:                  semantic.StalenessStale,
		Reason:                 semantic.StalenessReasonChunkerChanged,
		IndexedChunkingVersion: semantic.LegacyChunkingVersion,
		CurrentChunkingVersion: 2,
		LegacyChunking:         true,
	}

	axi := axiStaleness(s)
	if axi["legacy_chunking"] != true || axi["indexed_chunking_version"] != 1 || axi["current_chunking_version"] != 2 {
		t.Errorf("axiStaleness = %v, want legacy_chunking true and versions 1 and 2", axi)
	}

	line := stalenessLine(s)
	for _, w := range []string{"chunking version 1 (legacy: no version recorded)", "chunks with version 2", "llm-semantic index --force"} {
		if !strings.Contains(line, w) {
			t.Errorf("line lacks %q: %s", w, line)
		}
	}

	// A versioned mismatch is not called legacy.
	s.LegacyChunking = false
	if _, ok := axiStaleness(s)["legacy_chunking"]; ok {
		t.Error("a versioned mismatch carries legacy_chunking")
	}
	if strings.Contains(stalenessLine(s), "legacy") {
		t.Errorf("a versioned mismatch line says legacy: %s", stalenessLine(s))
	}
}
