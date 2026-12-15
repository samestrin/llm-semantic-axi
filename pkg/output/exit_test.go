package output

import (
	"errors"
	"fmt"
	"testing"

	goaxi "github.com/samestrin/go-axi"
)

// AXI requires a malformed invocation to fail LOUD and distinctly: exit 2, not
// the exit 1 that means "the tool itself failed". An agent cannot decide
// whether retrying is worthwhile when a typo in a flag name is reported the
// same way as a missing file.
//
// All three CLIs exited 1 for both. The strings below are the ones cobra
// actually produces, captured from the binaries rather than guessed:
//
//	$ llm-support --bogus        Error: unknown flag: --bogus
//	$ llm-support bogus-sub      Error: unknown command "bogus-sub" for "llm-support"
//	$ llm-semantic --bogus       Error: unknown flag: --bogus
//
// Matching on that text is a string match, so it is pinned here. A cobra
// upgrade that rewords either message must break this test rather than quietly
// downgrade every usage error back to exit 1.

func TestExitCodeForUsageErrors(t *testing.T) {
	for name, err := range map[string]error{
		"unknown long flag":     errors.New("unknown flag: --bogus"),
		"unknown short flag":    errors.New("unknown shorthand flag: 'x' in -x"),
		"unknown command":       errors.New(`unknown command "bogus-sub" for "llm-support"`),
		"unknown semantic cmd":  errors.New(`unknown command "bogus-sub" for "llm-semantic"`),
		"flag needs argument":   errors.New("flag needs an argument: --file"),
		"invalid argument":      errors.New(`invalid argument "nope" for "--depth" flag: strconv.ParseInt: parsing "nope": invalid syntax`),
		"wrapped unknown flag":  fmt.Errorf("running command: %w", errors.New("unknown flag: --bogus")),
		"required flag missing": errors.New(`required flag(s) "file" not set`),
		// cobra's positional-argument validators (args.go, v1.8.0). These were
		// exit 1, so `llm-semantic search` with no query read as a tool failure
		// worth retrying instead of a malformed invocation.
		"minimum args": errors.New("requires at least 1 arg(s), only received 0"),
		"maximum args": errors.New("accepts at most 1 arg(s), received 2"),
		"exact args":   errors.New("accepts 1 arg(s), received 0"),
		"range args":   errors.New("accepts between 1 and 2 arg(s), received 3"),
		// cobra's flag-group validators (flag_groups.go, v1.8.0). These were
		// exit 1, so `memory stats --prune` without --older-than read as a
		// tool failure worth retrying instead of a malformed invocation.
		"flags required together":  errors.New("if any flags in the group [prune older-than] are set they must all be set; missing [older-than]"),
		"flags one required":       errors.New("at least one of the flags in the group [a b] is required"),
		"flags mutually exclusive": errors.New("if any flags in the group [a b] are set none of the others can be; [a b] were all set"),
		// llm-semantic's own: contradictory output flags (epic 27 T1).
		"format conflict": errors.New("output flags --plain and --json cannot be combined: pick one"),
	} {
		t.Run(name, func(t *testing.T) {
			if got := ExitCodeFor(err); got != int(goaxi.ExitUsage) {
				t.Errorf("ExitCodeFor(%q) = %d, want %d (ExitUsage)",
					err, got, int(goaxi.ExitUsage))
			}
		})
	}
}

// TestExitCodeForTypedUsageError defends review round 2 item 1: a translated
// invocation error ("missing argument <symbol> for llm-semantic callers")
// carries none of cobra's wording, so no usage marker matches it; the type,
// wrapped or not, must still classify it as exit 2.
func TestExitCodeForTypedUsageError(t *testing.T) {
	err := &UsageError{Err: errors.New("missing argument <symbol> for llm-semantic callers")}
	for name, e := range map[string]error{"bare": err, "wrapped": fmt.Errorf("running: %w", err)} {
		if got := ExitCodeFor(e); got != int(goaxi.ExitUsage) {
			t.Errorf("%s: ExitCodeFor = %d, want %d (ExitUsage)", name, got, int(goaxi.ExitUsage))
		}
	}
	if err.Error() != "missing argument <symbol> for llm-semantic callers" {
		t.Errorf("UsageError changed the message: %q", err.Error())
	}
}

func TestExitCodeForRuntimeErrors(t *testing.T) {
	// A genuine failure stays exit 1. Widening the usage class until ordinary
	// errors fall into it would be worse than never having split them: the
	// caller would be told to fix its invocation when the tool actually broke.
	for name, err := range map[string]error{
		"missing file":     errors.New("open /nope.axi: no such file or directory"),
		"decode failure":   errors.New(`toon: line 1: field "a" is declared twice`),
		"permission":       errors.New("open /etc/shadow: permission denied"),
		"mentions a flag":  errors.New("the --json flag could not be applied to this result"),
		"mentions command": errors.New("command failed while writing output"),
		"accepts in prose": errors.New("the server accepts 3 connections, received 4"),
	} {
		t.Run(name, func(t *testing.T) {
			if got := ExitCodeFor(err); got != int(goaxi.ExitError) {
				t.Errorf("ExitCodeFor(%q) = %d, want %d (ExitError)",
					err, got, int(goaxi.ExitError))
			}
		})
	}
}

func TestExitCodeForNilIsSuccess(t *testing.T) {
	if got := ExitCodeFor(nil); got != int(goaxi.ExitOK) {
		t.Errorf("ExitCodeFor(nil) = %d, want %d", got, int(goaxi.ExitOK))
	}
}

func TestPrintErrorReturnsTheClassifiedCode(t *testing.T) {
	// PrintError is what every CLI passes to os.Exit, so the classification has
	// to reach the process status and not stop at a helper nobody calls.
	f := New(false, false, discard{})
	got, writeErr := f.PrintError(errors.New("unknown flag: --bogus"))
	if writeErr != nil {
		t.Fatalf("PrintError(usage): %v", writeErr)
	}
	if got != int(goaxi.ExitUsage) {
		t.Errorf("PrintError(usage) = %d, want %d", got, int(goaxi.ExitUsage))
	}
	got, writeErr = f.PrintError(errors.New("open /nope: no such file or directory"))
	if writeErr != nil {
		t.Fatalf("PrintError(runtime): %v", writeErr)
	}
	if got != int(goaxi.ExitError) {
		t.Errorf("PrintError(runtime) = %d, want %d", got, int(goaxi.ExitError))
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
