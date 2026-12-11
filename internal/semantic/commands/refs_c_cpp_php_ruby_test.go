package commands

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// cCppPHPRubySources holds one file per language epic 28.1 gave call edges.
// Each has a function called by another and a function nobody calls. Names
// differ per language because a bare call resolves to any lone function of
// that name in the language family.
var cCppPHPRubySources = []struct {
	file, callee, caller, idle, source string
}{
	{"sample.c", "c_helper", "c_run", "c_idle", `#include <stdio.h>

void c_helper(void) {
    puts("help");
}

void c_run(void) {
    c_helper();
}

void c_idle(void) {
    puts("idle");
}
`},
	{"sample.cpp", "cppHelper", "cppRun", "cppIdle", `#include <iostream>

void cppHelper() {
    std::cout << "help";
}

void cppRun() {
    cppHelper();
}

void cppIdle() {
    std::cout << "idle";
}
`},
	{"sample.php", "phpHelper", "phpRun", "phpIdle", `<?php
function phpHelper() {
    echo "help";
}

function phpRun() {
    phpHelper();
}

function phpIdle() {
    echo "idle";
}
`},
	{"sample.rb", "rb_helper", "rb_run", "rb_idle", `def rb_helper
  puts "help"
end

def rb_run
  rb_helper()
end

def rb_idle
  puts "idle"
end
`},
}

// TestCallersAnswerForCCppPHPAndRuby defends epic 28.1 T5: on an index built
// through the registered chunkers, callers on a C, C++, PHP or Ruby function
// names its same-file caller, and a function nobody calls gets "recorded in
// the call graph", not "not indexed for edges". Before these chunkers recorded
// edges, both questions answered "not indexed for edges", which is the answer
// that had to stop being true for these four languages.
func TestCallersAnswerForCCppPHPAndRuby(t *testing.T) {
	dir := newWorkspace(t)
	useEmbedder(t, newFakeEmbedder(t))
	for _, src := range cCppPHPRubySources {
		writeFile(t, filepath.Join(dir, src.file), src.source)
	}
	runIndexIn(t, ".", indexOpts{skipCalibration: true})

	for _, src := range cCppPHPRubySources {
		got := captureStdout(t, func() {
			if err := runCallers(context.Background(), src.callee, false, false, false); err != nil {
				t.Fatalf("callers %s: %v", src.callee, err)
			}
		})
		for _, want := range []string{"1 caller(s) of " + src.callee, src.file, src.caller} {
			if !strings.Contains(got, want) {
				t.Errorf("callers of %s lacks %q:\n%s", src.callee, want, got)
			}
		}

		empty := captureStdout(t, func() {
			if err := runCallers(context.Background(), src.idle, false, false, false); err != nil {
				t.Fatalf("callers %s: %v", src.idle, err)
			}
		})
		if !strings.Contains(empty, "recorded in the call graph") || strings.Contains(empty, "not indexed for edges") {
			t.Errorf("callers of uncalled %s = %q, want \"recorded in the call graph\" without \"not indexed for edges\"", src.idle, empty)
		}
	}
}
