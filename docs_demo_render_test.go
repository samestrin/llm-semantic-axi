package llmsemantic_test

// These tests run docs/demo/render.sh with a stubbed toolchain: every tool
// the script uses (fc-list, vhs, ttyd, ffmpeg, go, make) is a fake script on
// a private PATH, so no render, no build and no fontconfig ever really runs.
// They defend the shipped demo GIF that was rendered in VHS's serif fallback
// because JetBrains Mono was not installed: VHS reports nothing when the
// font is missing, so nothing downstream can catch it. The check has to stop
// the render before vhs is ever called.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// renderStubBin writes the given stub scripts into a fresh directory and
// returns it as a PATH. Real `grep` and `dirname` are linked in because the
// script pipes fc-list through grep and resolves its path with dirname, and
// both are pure read-only coreutils.
func renderStubBin(t *testing.T, tools map[string]string) string {
	t.Helper()
	bin := t.TempDir()
	for _, tool := range []string{"grep", "dirname"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s not on PATH: %v", tool, err)
		}
		if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range tools {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

// recordingStub is a stub body that appends one line to the marker file when
// the tool it stands in for is called.
const recordingStub = `printf '%s cwd=%s args=%s path=%s\n' "$0" "$(pwd)" "$*" "$PATH" >> "$RENDER_TEST_MARKERS"
`

// renderToolStubs are the tools render.sh needs, all recording and all
// succeeding. fc-list lists JetBrains Mono, so the font check passes.
func renderToolStubs() map[string]string {
	return map[string]string{
		"fc-list": `echo "JetBrains Mono:style=Regular"
`,
		"vhs":    recordingStub,
		"ttyd":   recordingStub,
		"ffmpeg": recordingStub,
		"go":     recordingStub,
		"make":   recordingStub,
	}
}

// runRenderSh runs docs/demo/render.sh from the repository root with the
// given PATH. It returns the combined output, the marker file path (created
// lazily by the stubs) and the exit code.
func runRenderSh(t *testing.T, bin string) (out, markers string, code int) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	markers = filepath.Join(t.TempDir(), "markers")
	cmd := exec.Command(bash, "docs/demo/render.sh")
	cmd.Dir = cwd
	cmd.Env = []string{"PATH=" + bin, "HOME=" + t.TempDir(), "RENDER_TEST_MARKERS=" + markers}
	combined, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(combined), markers, code
}

// markerLines returns the recorded tool invocations, or nil if no stub ran.
func markerLines(t *testing.T, markers string) []string {
	t.Helper()
	b, err := os.ReadFile(markers)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// TestRenderShIsExecutable: the docs tell the reader to run the script
// directly, so it must carry the executable bit in git.
func TestRenderShIsExecutable(t *testing.T) {
	st, err := os.Stat("docs/demo/render.sh")
	if err != nil {
		t.Fatalf("docs/demo/render.sh missing: %v", err)
	}
	if st.Mode()&0o111 == 0 {
		t.Fatalf("docs/demo/render.sh is not executable (mode %v)", st.Mode())
	}
}

// TestRenderShStopsBeforeVhsWhenFontMissing: with an fc-list that lists
// nothing, render.sh must exit non-zero naming the font, and must not call
// vhs (or build anything) first. This is the exact failure that shipped a
// serif-font demo GIF: VHS falls back silently, so only a check before the
// render catches it.
func TestRenderShStopsBeforeVhsWhenFontMissing(t *testing.T) {
	stubs := renderToolStubs()
	stubs["fc-list"] = "" // fontconfig with no JetBrains Mono installed
	bin := renderStubBin(t, stubs)
	out, markers, code := runRenderSh(t, bin)

	if code == 0 {
		t.Fatalf("render.sh exited 0 with no JetBrains Mono installed:\n%s", out)
	}
	if !strings.Contains(out, "JetBrains Mono") {
		t.Errorf("error does not name the missing font:\n%s", out)
	}
	if lines := markerLines(t, markers); len(lines) > 0 {
		t.Errorf("render.sh ran a tool before failing on the missing font:\n%s", lines)
	}
}

// TestRenderShStopsBeforeVhsWhenFontListedUnderAnotherName: fc-list output
// that does not contain the exact family must also stop the render; a font
// with a similar name is not the font the tape sets.
func TestRenderShStopsBeforeVhsWhenFontListedUnderAnotherName(t *testing.T) {
	stubs := renderToolStubs()
	stubs["fc-list"] = `echo "DejaVu Sans Mono:style=Book"
`
	bin := renderStubBin(t, stubs)
	out, markers, code := runRenderSh(t, bin)

	if code == 0 {
		t.Fatalf("render.sh exited 0 with only DejaVu Sans Mono installed:\n%s", out)
	}
	if !strings.Contains(out, "JetBrains Mono") {
		t.Errorf("error does not name the missing font:\n%s", out)
	}
	if lines := markerLines(t, markers); len(lines) > 0 {
		t.Errorf("render.sh ran a tool before failing on the missing font:\n%s", lines)
	}
}

// bigFontListStub is an fc-list from a font-rich machine (the demo is
// rendered on macOS): hundreds of kilobytes of output, with JetBrains Mono
// listed early. `grep -q` exits at the first match, so a piped fc-list is
// killed by SIGPIPE, and `set -o pipefail` turns that into a false
// "font not installed" — the exact bug that must stay impossible.
const bigFontListStub = `echo "JetBrains Mono:style=Regular"
i=0
while [ "$i" -lt 8000 ]; do
  echo "Some Font Face $i:style=Regular"
  i=$((i+1))
done
`

// TestRenderShAcceptsFontInLargeFontList: a font list far bigger than the
// pipe buffer that lists JetBrains Mono early must pass the font check and
// reach the render, not die reporting the font missing.
func TestRenderShAcceptsFontInLargeFontList(t *testing.T) {
	stubs := renderToolStubs()
	stubs["fc-list"] = bigFontListStub
	bin := renderStubBin(t, stubs)
	out, markers, code := runRenderSh(t, bin)

	if code != 0 {
		t.Fatalf("render.sh exited %d although fc-list lists JetBrains Mono:\n%s", code, out)
	}
	if strings.Contains(out, "not installed") {
		t.Errorf("render.sh reported the font missing although it is listed:\n%s", out)
	}
	var vhsCalled bool
	for _, line := range markerLines(t, markers) {
		if strings.Contains(line, "/vhs ") {
			vhsCalled = true
		}
	}
	if !vhsCalled {
		t.Errorf("render.sh never reached vhs with the font installed:\n%s", out)
	}
}

// TestRenderShReportsFcListFailure: fc-list itself failing is a tool
// failure, not a missing font. The error must say so, and the script must
// stop before running anything.
func TestRenderShReportsFcListFailure(t *testing.T) {
	stubs := renderToolStubs()
	stubs["fc-list"] = `echo "fc-list: fontconfig is broken" >&2
exit 3
`
	bin := renderStubBin(t, stubs)
	out, markers, code := runRenderSh(t, bin)

	if code == 0 {
		t.Fatalf("render.sh exited 0 although fc-list failed:\n%s", out)
	}
	if !strings.Contains(out, "fc-list failed") {
		t.Errorf("error does not report the fc-list failure:\n%s", out)
	}
	if strings.Contains(out, "is not installed") {
		t.Errorf("a failing fc-list was reported as a missing font:\n%s", out)
	}
	if lines := markerLines(t, markers); len(lines) > 0 {
		t.Errorf("render.sh ran a tool after fc-list failed:\n%s", lines)
	}
}

// TestRenderShRequiresVhsTtydFfmpeg: a missing vhs, ttyd or ffmpeg must stop
// the script with an error naming the tool, before the build.
func TestRenderShRequiresVhsTtydFfmpeg(t *testing.T) {
	for _, missing := range []string{"vhs", "ttyd", "ffmpeg"} {
		t.Run(missing, func(t *testing.T) {
			stubs := renderToolStubs()
			delete(stubs, missing)
			bin := renderStubBin(t, stubs)
			out, markers, code := runRenderSh(t, bin)

			if code == 0 {
				t.Fatalf("render.sh exited 0 with %s missing from PATH:\n%s", missing, out)
			}
			if !strings.Contains(out, missing) {
				t.Errorf("error does not name the missing tool %s:\n%s", missing, out)
			}
			for _, line := range markerLines(t, markers) {
				if strings.Contains(line, "/vhs") || strings.Contains(line, "/make") {
					t.Errorf("render.sh reached a render or build step with %s missing:\n%s", missing, line)
				}
			}
		})
	}
}

// TestRenderShBuildsThenRunsVhsFromRepoRoot: with every tool present and the
// font installed, the script builds with the repo's normal target and runs
// vhs on the tape from the repository root, with the freshly built binary's
// directory first on PATH. The stubs record what actually ran.
func TestRenderShBuildsThenRunsVhsFromRepoRoot(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	bin := renderStubBin(t, renderToolStubs())
	out, markers, code := runRenderSh(t, bin)

	if code != 0 {
		t.Fatalf("render.sh exited %d with every tool stub present:\n%s", code, out)
	}
	lines := markerLines(t, markers)
	var makeLine, vhsLine string
	for _, line := range lines {
		switch {
		case strings.Contains(line, "/make "):
			makeLine = line
		case strings.Contains(line, "/vhs "):
			vhsLine = line
		}
	}
	if makeLine == "" {
		t.Fatalf("render.sh did not run make:\n%s", out)
	}
	if !strings.Contains(makeLine, "args=build") || !strings.Contains(makeLine, "cwd="+cwd) {
		t.Errorf("make not run as `build` from the repository root: %s", makeLine)
	}
	if vhsLine == "" {
		t.Fatalf("render.sh did not run vhs:\n%s", out)
	}
	if !strings.Contains(vhsLine, "args=docs/demo/llm-semantic.tape") || !strings.Contains(vhsLine, "cwd="+cwd) {
		t.Errorf("vhs not run on the tape from the repository root: %s", vhsLine)
	}
	if !strings.Contains(vhsLine, "path="+filepath.Join(cwd, "build")+string(os.PathListSeparator)) {
		t.Errorf("vhs PATH does not put the build directory first: %s", vhsLine)
	}
}
