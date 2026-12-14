package quality

import (
	"errors"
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

// Defends `make bench-quality` against a summary that lost its header line
// and still returned nil: the header was written straight to w unchecked, so
// only a failure inside the table reached the caller.
func TestWriteSummaryReturnsAnyFailedWrite(t *testing.T) {
	r := twoCountResults()
	count := &failOn{n: -1}
	if err := WriteSummary(count, r); err != nil {
		t.Fatal(err)
	}
	writes := count.seen
	for n := 0; n < writes; n++ {
		if err := WriteSummary(&failOn{n: n}, r); err == nil {
			t.Fatalf("write %d of %d refused: WriteSummary returned nil", n+1, writes)
		}
	}
}
