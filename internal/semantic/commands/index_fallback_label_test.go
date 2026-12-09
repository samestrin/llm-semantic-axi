package commands

import (
	"strings"
	"testing"
)

// Defends the label a fallen-back file is reported under: a chunker that errors
// or panics windows a file without saying anything is wrong with its syntax,
// and a parse stopped by its time budget says nothing about the syntax either,
// so neither may print "(parse failed)". Each group carries its own count, and
// a clean run prints nothing.
func TestPrintFallbackNamesEachReason(t *testing.T) {
	out := captureStdout(t, func() {
		printFallback(4,
			[]string{"/w/broken.py", "/w/panicked.ts", "/w/alsobroken.py", "/w/slow.php"},
			[]string{"/w/slow.php"},
			[]string{"/w/panicked.ts"})
	})
	if !strings.Contains(out, "Chunked 2 files as text windows (parse failed):") {
		t.Errorf("parse-failure group missing or miscounted:\n%s", out)
	}
	if !strings.Contains(out, "Chunked 1 files as text windows (parse budget):\n  - /w/slow.php\n") {
		t.Errorf("parse-budget group missing, miscounted or not naming slow.php:\n%s", out)
	}
	if !strings.Contains(out, "Chunked 1 files as text windows (chunker failed):") {
		t.Errorf("chunker-failure group missing or miscounted:\n%s", out)
	}
	if strings.Count(out, "slow.php") != 1 || strings.Count(out, "panicked.ts") != 1 {
		t.Errorf("a budgeted or chunker-failed file is listed in more than one group:\n%s", out)
	}

	if clean := captureStdout(t, func() { printFallback(0, nil, nil, nil) }); clean != "" {
		t.Errorf("a clean run printed %q, want nothing", clean)
	}
}
