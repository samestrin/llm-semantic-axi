//go:build linux

package benchmarks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeIndexCLI writes a shell script standing in for one llm-semantic build.
// --version prints version. index refuses an --index-dir that already holds
// anything (the comparison promises an empty index every run), logs "<name>
// <index-dir> <api-url> <storage>" to $FAKE_LOG, then prints first on its
// first call and later from its second call on, or exits with exitCode.
func fakeIndexCLI(t *testing.T, name, version, first, later string, exitCode int) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = --version ]; then echo %q; exit 0; fi
[ "$1" = index ] || { echo "unexpected command $1" >&2; exit 2; }
idx=""; api=""; storage=""; prev=""
for a in "$@"; do
  case "$prev" in --index-dir) idx=$a ;; --api-url) api=$a ;; --storage) storage=$a ;; esac
  prev=$a
done
[ -n "$idx" ] || { echo "no --index-dir" >&2; exit 2; }
if [ -d "$idx" ] && [ -n "$(ls -A "$idx")" ]; then echo "index dir $idx is not empty" >&2; exit 3; fi
mkdir -p "$idx" && echo db > "$idx/semantic.db"
[ -n "$FAKE_LOG" ] && echo "%s $idx $api $storage" >> "$FAKE_LOG"
if [ %d -ne 0 ]; then echo "%s index broke" >&2; exit %d; fi
counter=%q
n=$(( $(cat "$counter" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$counter"
if [ "$n" -ge 2 ]; then echo %q; else echo %q; fi
`, version, name, exitCode, name, exitCode, filepath.Join(dir, "calls"), later, first)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func indexJSON(files, chunks, fallback int) string {
	return fmt.Sprintf(`{"files_processed":%d,"files_skipped":0,"chunks_created":%d,"files_fallback":%d,"errors":[]}`, files, chunks, fallback)
}

// writeTree writes each relative path under root with a one-line body.
func writeTree(t *testing.T, root string, paths ...string) {
	t.Helper()
	for _, p := range paths {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("// "+p+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func indexCostConfig(t *testing.T, oldCLI, newCLI, root string) IndexCostConfig {
	t.Helper()
	return IndexCostConfig{
		OldCLI: oldCLI, NewCLI: newCLI, OutDir: t.TempDir(),
		Corpora: []IndexCostCorpus{{Language: "go", Root: root}},
		Limit:   300, Warmup: 1, Runs: 3, Latency: 0,
		Now:     func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) },
		Machine: func() (Machine, error) { return samplePerf().Machine, nil },
		Log:     func(string) {},
	}
}

// Defends the task's "Done when": a child that exits non-zero yields an
// error, never a wall time or an RSS. Without this a crashed index (the
// v0.13.4 C# OOM kill is the live case) would be reported as a fast one.
func TestMeasureChildRefusesANonZeroExit(t *testing.T) {
	cli := fakeIndexCLI(t, "old", "v-old", indexJSON(1, 1, 0), indexJSON(1, 1, 0), 3)
	run, err := measureChild(context.Background(), cli, t.TempDir(),
		[]string{"index", ".", "--index-dir", filepath.Join(t.TempDir(), "idx")}, (*os.ProcessState).SysUsage)
	if err == nil {
		t.Fatalf("a child exiting 3 was measured: %+v", run)
	}
	if !strings.Contains(err.Error(), "exit status 3") || !strings.Contains(err.Error(), "old index broke") {
		t.Errorf("error does not carry the exit status and stderr: %v", err)
	}
	if run.Wall != 0 || run.MaxRSSKiB != 0 {
		t.Errorf("a failed run still returned numbers: %+v", run)
	}
}

// Defends the task's "Done when": when the operating system hands back no
// resource usage, peak memory was not measured, so the run fails rather than
// reporting 0 KiB. Each shape a missing usage can take is covered.
func TestMaxRSSKiBRefusesMissingUsage(t *testing.T) {
	for name, usage := range map[string]any{
		"nil interface":     nil,
		"nil rusage":        (*syscall.Rusage)(nil),
		"zero maxrss":       &syscall.Rusage{},
		"negative maxrss":   &syscall.Rusage{Maxrss: -1},
		"not a rusage":      "usage",
		"rusage, not a ptr": syscall.Rusage{Maxrss: 10},
	} {
		if kib, err := maxRSSKiB(usage); err == nil {
			t.Errorf("%s: reported %d KiB", name, kib)
		}
	}
	if kib, err := maxRSSKiB(&syscall.Rusage{Maxrss: 4096}); err != nil || kib != 4096 {
		t.Errorf("a real usage: got %d, %v; want 4096 KiB", kib, err)
	}
}

// Defends the task's "Done when" end to end: a child that exits 0 but whose
// usage comes back nil fails the whole comparison, and neither output file is
// written, so no table can show a memory figure nobody measured.
func TestRunIndexCostFailsWhenUsageIsMissing(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, "a.go", "b.go")
	j := indexJSON(2, 4, 0)
	cfg := indexCostConfig(t,
		fakeIndexCLI(t, "old", "v-old", j, j, 0), fakeIndexCLI(t, "new", "v-new", j, j, 0), root)
	cfg.SysUsage = func(*os.ProcessState) any { return nil }
	err := RunIndexCost(context.Background(), cfg, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "resource usage") {
		t.Fatalf("missing usage: %v", err)
	}
	assertNoIndexCostOutput(t, cfg.OutDir)
}

// Defends the same criterion through the whole command: a version whose
// index exits non-zero fails the comparison and writes nothing.
func TestRunIndexCostFailsWhenOneVersionExitsNonZero(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, "a.go")
	j := indexJSON(1, 2, 0)
	cfg := indexCostConfig(t,
		fakeIndexCLI(t, "old", "v-old", j, j, 137), fakeIndexCLI(t, "new", "v-new", j, j, 0), root)
	err := RunIndexCost(context.Background(), cfg, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "exit status 137") || !strings.Contains(err.Error(), "old") {
		t.Fatalf("old index exiting 137: %v", err)
	}
	assertNoIndexCostOutput(t, cfg.OutDir)
}

func assertNoIndexCostOutput(t *testing.T, dir string) {
	t.Helper()
	for _, f := range []string{IndexCostJSONFile, IndexCostResultsFile} {
		if _, err := os.Stat(filepath.Join(dir, f)); !os.IsNotExist(err) {
			t.Errorf("%s written by a failed run", f)
		}
	}
}

// Defends the measuring path: each version runs one warmup and three
// measured indexes, every one into an empty index directory of its own
// through the loopback fake embedder and sqlite; the results carry a wall
// time and a peak RSS per measured run, the denominators, and land only in
// the scratch output directory.
func TestRunIndexCostMeasuresBothVersions(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, "a.go", "b.go", "c.go")
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("FAKE_LOG", log)
	cfg := indexCostConfig(t,
		fakeIndexCLI(t, "old", "v-old", indexJSON(3, 7, 1), indexJSON(3, 7, 1), 0),
		fakeIndexCLI(t, "new", "v-new", indexJSON(3, 9, 0), indexJSON(3, 9, 0), 0), root)
	var out bytes.Buffer
	if err := RunIndexCost(context.Background(), cfg, &out); err != nil {
		t.Fatal(err)
	}
	r, err := ReadIndexCost(filepath.Join(cfg.OutDir, IndexCostJSONFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Languages) != 1 {
		t.Fatalf("got %d languages, want 1", len(r.Languages))
	}
	l := r.Languages[0]
	if l.Selected != 3 || l.ListSHA256 != hashList("a.go", "b.go", "c.go") {
		t.Errorf("selection = %d files, %s", l.Selected, l.ListSHA256)
	}
	for _, v := range []struct {
		got                     IndexCostVersion
		version                 string
		files, chunks, fallback int
	}{{l.Old, "v-old", 3, 7, 1}, {l.New, "v-new", 3, 9, 0}} {
		if v.got.Version != v.version || v.got.Files != v.files || v.got.Chunks != v.chunks || v.got.Fallback != v.fallback {
			t.Errorf("%s: %+v", v.version, v.got)
		}
		if len(v.got.WallNS) != 3 || len(v.got.MaxRSSKiB) != 3 {
			t.Errorf("%s: %d wall times and %d RSS figures for 3 runs", v.version, len(v.got.WallNS), len(v.got.MaxRSSKiB))
		}
		for i := range v.got.WallNS {
			if v.got.WallNS[i] <= 0 || v.got.MaxRSSKiB[i] <= 0 {
				t.Errorf("%s run %d: %d ns, %d KiB", v.version, i+1, v.got.WallNS[i], v.got.MaxRSSKiB[i])
			}
		}
	}
	if r.Embedder.LatencyMicros != 0 || r.Warmup != 1 || r.Runs != 3 {
		t.Errorf("method stamps wrong: %+v warmup %d runs %d", r.Embedder, r.Warmup, r.Runs)
	}

	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 8 {
		t.Fatalf("%d index runs, want 2 versions x (1 warmup + 3 runs):\n%s", len(lines), data)
	}
	dirs := map[string]string{}
	for _, line := range lines {
		f := strings.Fields(line)
		if len(f) != 4 || !strings.HasPrefix(f[2], "http://127.0.0.1:") || f[3] != "sqlite" {
			t.Fatalf("index run not pointed at the loopback embedder and sqlite: %q", line)
		}
		if prev, ok := dirs[f[0]]; ok && prev != f[1] {
			t.Errorf("%s indexed into %s and %s", f[0], prev, f[1])
		}
		dirs[f[0]] = f[1]
	}
	if dirs["old"] == "" || dirs["old"] == dirs["new"] {
		t.Errorf("old and new share an index directory: %v", dirs)
	}

	md, err := os.ReadFile(filepath.Join(cfg.OutDir, IndexCostResultsFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"v-old", "v-new", "| go | 3 | 3 / 3 | 7 / 9 | 1 / 0 |"} {
		if !strings.Contains(string(md), want) || !strings.Contains(out.String(), want) {
			t.Errorf("table lacks %q:\n%s", want, md)
		}
	}
	entries, _ := os.ReadDir(cfg.OutDir)
	if len(entries) != 2 {
		t.Errorf("output directory holds %d entries, want only the JSON and the table", len(entries))
	}
}

// Defends "matching denominators": if old and new indexed a different number
// of files from the same selection, their times are not comparable, so the
// comparison fails instead of printing them side by side.
func TestRunIndexCostRefusesDifferentFileCounts(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, "a.go", "b.go")
	cfg := indexCostConfig(t,
		fakeIndexCLI(t, "old", "v-old", indexJSON(2, 4, 0), indexJSON(2, 4, 0), 0),
		fakeIndexCLI(t, "new", "v-new", indexJSON(1, 4, 0), indexJSON(1, 4, 0), 0), root)
	err := RunIndexCost(context.Background(), cfg, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "old indexed 2 files, new 1") {
		t.Fatalf("different file counts: %v", err)
	}
	assertNoIndexCostOutput(t, cfg.OutDir)
}

// Defends the per-version denominators: a version whose file, chunk or
// fallback counts change between runs of the same input is not measuring one
// thing, so the comparison fails rather than reporting the last run's counts.
func TestRunIndexCostRefusesCountsThatDriftBetweenRuns(t *testing.T) {
	for name, later := range map[string]string{
		"files":    indexJSON(3, 5, 0),
		"chunks":   indexJSON(2, 6, 0),
		"fallback": indexJSON(2, 5, 1),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeTree(t, root, "a.go", "b.go")
			first := indexJSON(2, 5, 0)
			cfg := indexCostConfig(t,
				fakeIndexCLI(t, "old", "v-old", first, first, 0),
				fakeIndexCLI(t, "new", "v-new", first, later, 0), root)
			err := RunIndexCost(context.Background(), cfg, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), "new") || !strings.Contains(err.Error(), "run 2") {
				t.Fatalf("counts drifting between runs: %v", err)
			}
		})
	}
}

// Defends against reporting a run that did not index: unparseable output, no
// chunks, no files, reported errors, or an output with no fallback count (an
// absent count would read as zero fallbacks) each fail the comparison.
func TestRunIndexCostRefusesARunThatDidNotIndex(t *testing.T) {
	for name, out := range map[string]string{
		"not json":         "indexed",
		"no chunks":        indexJSON(1, 0, 0),
		"no files":         indexJSON(0, 3, 0),
		"errors":           `{"files_processed":1,"chunks_created":2,"files_fallback":0,"errors":["boom"]}`,
		"no fallback key":  `{"files_processed":1,"chunks_created":2,"errors":[]}`,
		"skipped reported": `{"files_processed":1,"files_skipped":1,"chunks_created":2,"files_fallback":0,"errors":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeTree(t, root, "a.go")
			good := indexJSON(1, 2, 0)
			cfg := indexCostConfig(t,
				fakeIndexCLI(t, "old", "v-old", good, good, 0),
				fakeIndexCLI(t, "new", "v-new", out, out, 0), root)
			if err := RunIndexCost(context.Background(), cfg, &bytes.Buffer{}); err == nil {
				t.Fatalf("output %q was accepted", out)
			}
			assertNoIndexCostOutput(t, cfg.OutDir)
		})
	}
}

// Defends against comparing a binary with itself: the same path, or two
// binaries reporting one version, would print a comparison of nothing.
func TestRunIndexCostRefusesTheSameBuildTwice(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, "a.go")
	j := indexJSON(1, 2, 0)
	old := fakeIndexCLI(t, "old", "v-same", j, j, 0)
	for name, newCLI := range map[string]string{
		"same path":    old,
		"same version": fakeIndexCLI(t, "new", "v-same", j, j, 0),
	} {
		cfg := indexCostConfig(t, old, newCLI, root)
		if err := RunIndexCost(context.Background(), cfg, &bytes.Buffer{}); err == nil {
			t.Errorf("%s: comparison ran", name)
		}
	}
}

// Defends the shared file selection with T2: files are picked by the
// parse-errors rule (extension match, root-relative slash paths, bytewise
// order, first N), copied with their paths into the scratch corpus, and the
// list hash is the parse-errors hash of that list.
func TestSelectIndexFilesFollowsTheParseErrorsRule(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, "b.go", "a/z.go", "B.go", "a.go", "notes.md", "c.go.txt", "d.go")
	got, err := SelectIndexFiles(root, []string{"go"}, 4)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"B.go", "a.go", "a/z.go", "b.go"}; !reflect.DeepEqual(got, want) {
		t.Errorf("selection = %v, want %v", got, want)
	}
	dst := filepath.Join(t.TempDir(), "corpus")
	if err := CopySelection(root, dst, got); err != nil {
		t.Fatal(err)
	}
	var copied []string
	_ = filepath.WalkDir(dst, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dst, p)
			copied = append(copied, filepath.ToSlash(rel))
		}
		return err
	})
	sort.Strings(copied)
	if !reflect.DeepEqual(copied, got) {
		t.Errorf("copied %v, selected %v", copied, got)
	}
	if body, _ := os.ReadFile(filepath.Join(dst, "a", "z.go")); string(body) != "// a/z.go\n" {
		t.Errorf("copied body = %q", body)
	}
	if ListHash(got) != hashList(got...) {
		t.Errorf("ListHash disagrees with the parse-errors hash")
	}
}

// Defends against a language whose root holds none of its files being
// reported as zero cost.
func TestRunIndexCostRefusesAnEmptySelection(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, "notes.md")
	j := indexJSON(1, 2, 0)
	cfg := indexCostConfig(t, fakeIndexCLI(t, "old", "v-old", j, j, 0), fakeIndexCLI(t, "new", "v-new", j, j, 0), root)
	if err := RunIndexCost(context.Background(), cfg, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "no files") {
		t.Fatalf("empty selection: %v", err)
	}
}

// Defends the language table: every tree-sitter language parse-errors
// measures plus the Go control is known, with the extensions its chunker
// registers.
func TestIndexCostLanguagesCoverTheTwelveCorpora(t *testing.T) {
	for _, lang := range []string{"go", "python", "javascript", "typescript", "rust", "java", "csharp", "kotlin", "php", "ruby", "c", "cpp"} {
		if len(IndexCostExtensions[lang]) == 0 {
			t.Errorf("%s has no extensions", lang)
		}
	}
	if len(IndexCostExtensions) != 12 {
		t.Errorf("%d languages, want 12", len(IndexCostExtensions))
	}
}

// Defends the default usage source against a real process: with the kernel's
// own rusage (no injected hook), a finished child yields a positive wall time
// and peak RSS.
func TestMeasureChildReadsTheChildsPeakRSS(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	run, err := measureChild(context.Background(), sh, t.TempDir(), []string{"-c", "true"}, (*os.ProcessState).SysUsage)
	if err != nil {
		t.Fatal(err)
	}
	if run.Wall <= 0 || run.MaxRSSKiB <= 0 {
		t.Errorf("sh -c true: %+v", run)
	}
}

func hashList(paths ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(paths, "\n")))
	return hex.EncodeToString(sum[:])
}

// Defends the recorded exclusion: a file named for exclusion (the v0.13.4 C#
// out-of-memory file is the live case) is left out of the indexed copy for
// both builds and listed in the results, the list hash still covers the full
// parse-errors selection, and a path that is not in the selection is an error
// rather than a silent no-op.
func TestRunIndexCostRecordsAnExcludedFile(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, "a.go", "b.go", "c.go")
	j := indexJSON(2, 4, 0)
	cfg := indexCostConfig(t, fakeIndexCLI(t, "old", "v-old", j, j, 0), fakeIndexCLI(t, "new", "v-new", j, j, 0), root)
	cfg.Corpora[0].Exclude = []string{"b.go"}
	var out bytes.Buffer
	if err := RunIndexCost(context.Background(), cfg, &out); err != nil {
		t.Fatal(err)
	}
	r, err := ReadIndexCost(filepath.Join(cfg.OutDir, IndexCostJSONFile))
	if err != nil {
		t.Fatal(err)
	}
	l := r.Languages[0]
	if l.Selected != 3 || l.ListSHA256 != hashList("a.go", "b.go", "c.go") || !reflect.DeepEqual(l.Excluded, []string{"b.go"}) {
		t.Errorf("selected %d, hash %s, excluded %v", l.Selected, l.ListSHA256, l.Excluded)
	}
	if !strings.Contains(out.String(), "| go | 3 (1 excluded) |") || !strings.Contains(out.String(), "`b.go`") {
		t.Errorf("table does not show the exclusion:\n%s", out.String())
	}

	cfg.OutDir = t.TempDir()
	cfg.Corpora[0].Exclude = []string{"z.go"}
	if err := RunIndexCost(context.Background(), cfg, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "z.go") {
		t.Fatalf("excluding a path outside the selection: %v", err)
	}
}

// Defends that an excluded file is really absent from what both builds
// index: the copied corpus lacks it.
func TestCopySelectionLeavesExcludedFilesOut(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, "a.go", "b.go")
	keep, err := applyExclusions([]string{"a.go", "b.go"}, []string{"b.go"})
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "c")
	if err := CopySelection(root, dst, keep); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "b.go")); !os.IsNotExist(err) {
		t.Errorf("excluded file was copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "a.go")); err != nil {
		t.Errorf("kept file missing: %v", err)
	}
}
