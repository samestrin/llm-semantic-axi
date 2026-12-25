package commands

import (
	"regexp"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/samestrin/llm-semantic-axi/v2/pkg/output"
)

// Epic 63 T1. An index built by an older chunking version holds other symbol IDs
// than this binary would store, or none at all, so a sym lookup over it answers
// "not found" for a symbol that is in the source. The answer has to name the rebuild.

const rebuildLine = "Run llm-semantic index --force to rebuild the index"

// leadingRebuildLine matches a TOON help[] whose first entry is the rebuild.
var leadingRebuildLine = regexp.MustCompile(`(?m)^help\[\d+\]: "?` + rebuildLine)

// unknownSymMessage is the whole error message when no rebuild is needed.
const unknownSymMessage = `symbol ID "` + unknownSym + `" not found`

// lookUpUnknownSym runs command for a sym the index does not hold and renders the
// failure the way cmd/llm-semantic/main.go does.
func lookUpUnknownSym(t *testing.T, command, format string) (message, rendered string) {
	t.Helper()
	out, err := runRootErr(t, command, unknownSym, format, "--api-url", apiURL)
	if err == nil {
		t.Fatalf("%s of an unknown sym succeeded:\n%s", command, out)
	}
	if out != "" {
		t.Errorf("%s printed output before failing:\n%s", command, out)
	}
	var sb strings.Builder
	code, writeErr := output.New(GlobalJSONOutput, GlobalMinOutput, &sb).PrintError(err)
	if writeErr != nil {
		t.Fatalf("PrintError: %v", writeErr)
	}
	if code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
	return err.Error(), sb.String()
}

// assertErrorKeys defends the fixed --json error schema: the hint is in the
// message, never a new key.
func assertErrorKeys(t *testing.T, rendered, message string) {
	t.Helper()
	var payload map[string]any
	decodeJSON(t, rendered, &payload)
	if len(payload) != 2 || payload["error"] != true || payload["message"] != message {
		t.Errorf("--json error = %v, want only error: true and message %q", payload, message)
	}
}

// TestUnknownSymOverAnOlderChunkerNamesTheRebuild defends the dead end: "symbol ID
// not found" over an index of an older chunking version said nothing about the
// rebuild, the one step that makes the lookup work. help[] reaches only --axi, so
// the message itself has to carry it.
func TestUnknownSymOverAnOlderChunkerNamesTheRebuild(t *testing.T) {
	for _, command := range []string{"callers", "refs", "impact"} {
		for _, format := range []string{"--axi", "--json", "--plain"} {
			t.Run(command+"/"+format, func(t *testing.T) {
				stalenessWorkspace(t, indexFresh)
				recordChunkingVersion(t, semantic.CurrentChunkingVersion-1)

				message, rendered := lookUpUnknownSym(t, command, format)

				if want := unknownSymMessage + ". " + rebuildLine; message != want {
					t.Errorf("message = %q, want %q", message, want)
				}
				switch format {
				case "--json":
					assertErrorKeys(t, rendered, message)
				case "--plain":
					if rendered != "Error: "+message+"\n" {
						t.Errorf("plain error = %q, want the message alone", rendered)
					}
				case "--axi":
					if n := strings.Count(rendered, rebuildLine); n != 2 {
						t.Errorf("--axi names the rebuild %d times, want once in message and once in help[]:\n%s", n, rendered)
					}
					if !leadingRebuildLine.MatchString(rendered) {
						t.Errorf("--axi help[] does not lead with the rebuild:\n%s", rendered)
					}
					// The steps for a wrong sym are still offered.
					if !strings.Contains(rendered, "copy `sym` from the intended result") {
						t.Errorf("--axi help[] lost the existing next steps:\n%s", rendered)
					}
				}
			})
		}
	}
}

// TestUnknownSymOverACurrentChunkerNamesNoRebuild: a rebuild cannot produce a sym
// the source does not have, so an index of this chunking version, even one behind
// HEAD, must not send the caller to do one.
func TestUnknownSymOverACurrentChunkerNamesNoRebuild(t *testing.T) {
	for _, kind := range []string{indexFresh, indexStale} {
		for _, format := range []string{"--axi", "--json", "--plain"} {
			t.Run(kind+"/"+format, func(t *testing.T) {
				stalenessWorkspace(t, kind)

				message, rendered := lookUpUnknownSym(t, "callers", format)

				if message != unknownSymMessage {
					t.Errorf("message = %q, want %q", message, unknownSymMessage)
				}
				if strings.Contains(rendered, "--force") {
					t.Errorf("a current index is told to rebuild:\n%s", rendered)
				}
				if format == "--json" {
					assertErrorKeys(t, rendered, message)
				}
			})
		}
	}
}
