package main

import (
	"errors"
	"strings"
	"testing"
)

// failOn accepts every write but the nth (from 0), which it refuses, so a
// report that drops one write and carries on cannot pass for one that
// stopped. It counts the writes it is given in seen.
type failOn struct{ n, seen int }

func (f *failOn) Write(p []byte) (int, error) {
	f.seen++
	if f.seen-1 == f.n {
		return 0, errors.New("disk full")
	}
	return len(p), nil
}

// Defends the measurement against exiting 0 on a table it never wrote: a
// stdout that refuses any one write of the table or the -files list must give
// an error exit that names the failure.
func TestRunFailsWhenTheTableCannotBeWritten(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "pkg/bad.py", []byte("def f(:\n"))
	writeFile(t, root, "pkg/good.py", []byte("def f(x):\n    return x\n"))
	args := []string{"-files", "-python", root}
	count := &failOn{n: -1}
	var errOut strings.Builder
	if code := run(args, count, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr: %s", code, errOut.String())
	}
	writes := count.seen
	if writes < 2 {
		t.Fatalf("only %d writes; the table and the -files list should each make at least one", writes)
	}
	for n := 0; n < writes; n++ {
		var errOut strings.Builder
		if code := run(args, &failOn{n: n}, &errOut); code != 1 {
			t.Fatalf("write %d of %d refused: exit %d, want 1", n+1, writes, code)
		}
		if !strings.Contains(errOut.String(), "disk full") {
			t.Fatalf("write %d of %d refused: stderr = %q, want it to name the failure", n+1, writes, errOut.String())
		}
	}
}
