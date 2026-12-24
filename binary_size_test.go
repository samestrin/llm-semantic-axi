package llmsemantic_test

// These tests run .github/scripts/check-binary-size.sh, the CI gate on the
// default binary's growth, with a fake `go` whose "binary" is as many bytes as
// the checked-out tree's `size` file says. They defend Epic 31's promise that
// the bring-your-own-endpoint default stays as small as it was.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSizedGo refuses any target but linux/amd64, logs its arguments, and
// writes the number of bytes named by ./size. A size of "broken" fails to build.
const fakeSizedGo = `#!/bin/sh
[ "$GOOS/$GOARCH" = linux/amd64 ] || { echo "built for $GOOS/$GOARCH" >&2; exit 1; }
out=""; args=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift ;;
    *) args="$args $1" ;;
  esac
  shift
done
echo "$args" >> "$GO_LOG"
size=$(cat size)
[ "$size" != broken ] || { echo "does not compile" >&2; exit 1; }
head -c "$size" /dev/zero > "$out"
`

// runSizeCheck commits base's size, then head's on top, and compares HEAD with
// baseRef. It returns the output, the exit code and the logged go arguments.
func runSizeCheck(t *testing.T, base, head, baseRef string) (string, int, []string) {
	t.Helper()
	for _, tool := range []string{"bash", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not on PATH: %v", tool, err)
		}
	}
	script, err := filepath.Abs(".github/scripts/check-binary-size.sh")
	if err != nil {
		t.Fatal(err)
	}
	repo, bin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(fakeSizedGo), 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	git("init", "-q")
	for _, size := range []string{base, head} {
		if err := os.WriteFile(filepath.Join(repo, "size"), []byte(size+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "size")
		git("commit", "-q", "--allow-empty", "-m", size)
	}

	log := filepath.Join(t.TempDir(), "go.log")
	cmd := exec.Command("bash", script, baseRef)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "GO_LOG="+log)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	if trees := git("worktree", "list"); strings.Count(trees, "\n") != 1 {
		t.Errorf("the base worktree was left behind:\n%s", trees)
	}
	logged, _ := os.ReadFile(log)
	return string(out), code, strings.Split(strings.TrimSuffix(string(logged), "\n"), "\n")
}

// TestBinarySizeCheckLimit: growth above 1% must fail and anything up to and
// including 1% must pass. The failing rows also catch a swapped base and head,
// which would report every growth as a shrink.
func TestBinarySizeCheckLimit(t *testing.T) {
	for _, tc := range []struct {
		name, base, head string
		wantCode         int
	}{
		{"unchanged", "100000", "100000", 0},
		{"smaller", "100000", "50000", 0},
		{"exactly 1% larger", "100000", "101000", 0},
		{"one byte over 1%", "100000", "101001", 1},
		{"a large dependency linked", "100000", "150000", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, code, builds := runSizeCheck(t, tc.base, tc.head, "HEAD^1")
			if code != tc.wantCode {
				t.Errorf("exit %d, want %d:\n%s", code, tc.wantCode, out)
			}
			if gotError := strings.Contains(out, "::error::"); gotError != (tc.wantCode != 0) {
				t.Errorf("::error:: annotation present = %v with exit %d:\n%s", gotError, code, out)
			}
			for _, size := range []string{tc.base, tc.head} {
				if !strings.Contains(out, size+" bytes") {
					t.Errorf("output does not report %s bytes:\n%s", size, out)
				}
			}
			// Different flags on the two sides would measure the flags.
			if len(builds) != 2 || builds[0] != builds[1] || !strings.HasSuffix(builds[0], " ./cmd/llm-semantic") {
				t.Errorf("want two identical builds of ./cmd/llm-semantic, got %q", builds)
			}
		})
	}
}

// TestBinarySizeCheckFailsWhenItCannotMeasure: a comparison that never happened
// must not be a pass. A shallow checkout has no HEAD^1, either side can fail to
// compile, and an empty output file is smaller than any base.
func TestBinarySizeCheckFailsWhenItCannotMeasure(t *testing.T) {
	for _, tc := range []struct{ name, base, head, ref string }{
		{"base commit missing", "100000", "100000", "HEAD~5"},
		{"no base given", "100000", "100000", ""},
		{"base does not build", "broken", "100000", "HEAD^1"},
		{"head does not build", "100000", "broken", "HEAD^1"},
		{"base binary empty", "0", "0", "HEAD^1"},
		{"head binary empty", "100000", "0", "HEAD^1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, code, _ := runSizeCheck(t, tc.base, tc.head, tc.ref)
			if code != 1 || !strings.Contains(out, "::error::") {
				t.Errorf("exit %d without a measurement, want 1 and an ::error:: line:\n%s", code, out)
			}
		})
	}
}
