package commands

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// settingsOf reads and parses a project's .claude/settings.json.
func settingsOf(t *testing.T, dir string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ".claude", "settings.json"))
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("settings is not valid JSON: %v\n%s", err, b)
	}
	return m
}

// sessionStartCommands lists every hook command registered for SessionStart.
func sessionStartCommands(t *testing.T, settings map[string]any) []string {
	t.Helper()
	var cmds []string
	hooks, _ := settings["hooks"].(map[string]any)
	groups, _ := hooks["SessionStart"].([]any)
	for _, g := range groups {
		inner, _ := g.(map[string]any)["hooks"].([]any)
		for _, h := range inner {
			if c, ok := h.(map[string]any)["command"].(string); ok {
				cmds = append(cmds, c)
			}
		}
	}
	return cmds
}

// homeGuard points HOME at an empty directory and returns a check that it is
// still empty. Defends the promise that setup writes only project-local files.
func homeGuard(t *testing.T) func() {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return func() {
		t.Helper()
		entries, _ := os.ReadDir(home)
		if len(entries) != 0 {
			t.Errorf("setup touched the home directory: %v", entries)
		}
	}
}

// TestSetupWritesHookAndSkill defends the core contract: both files exist with
// the content a Claude Code session will actually load.
func TestSetupWritesHookAndSkill(t *testing.T) {
	withPlain(t)
	dir := t.TempDir()
	homeOK := homeGuard(t)

	var out bytes.Buffer
	if err := runSetup(&out, dir, setupOptions{}); err != nil {
		t.Fatalf("runSetup: %v", err)
	}

	cmds := sessionStartCommands(t, settingsOf(t, dir))
	if len(cmds) != 1 || cmds[0] != setupHookCommand {
		t.Errorf("SessionStart commands = %v, want [%q]", cmds, setupHookCommand)
	}
	skill, err := os.ReadFile(filepath.Join(dir, ".claude", "skills", "llm-semantic", "SKILL.md"))
	if err != nil {
		t.Fatalf("skill not written: %v", err)
	}
	if !strings.HasPrefix(string(skill), "---\nname: llm-semantic\ndescription: ") {
		t.Errorf("skill lacks frontmatter with name and description:\n%s", skill)
	}
	for _, want := range []string{filepath.Join(".claude", "settings.json"), filepath.Join(".claude", "skills", "llm-semantic", "SKILL.md")} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output does not print the path %q:\n%s", want, out.String())
		}
	}
	homeOK()
}

// TestSetupSecondRunChangesNothingAndSaysSo defends idempotency: no duplicate
// hook entry, no byte changed, and the output must not claim a write.
func TestSetupSecondRunChangesNothingAndSaysSo(t *testing.T) {
	withPlain(t)
	dir := t.TempDir()
	if err := runSetup(&bytes.Buffer{}, dir, setupOptions{}); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(dir, ".claude", "settings.json")
	skill := filepath.Join(dir, ".claude", "skills", "llm-semantic", "SKILL.md")
	before1, _ := os.ReadFile(settings)
	before2, _ := os.ReadFile(skill)

	var out bytes.Buffer
	if err := runSetup(&out, dir, setupOptions{}); err != nil {
		t.Fatal(err)
	}
	after1, _ := os.ReadFile(settings)
	after2, _ := os.ReadFile(skill)
	if !bytes.Equal(before1, after1) || !bytes.Equal(before2, after2) {
		t.Error("a second run changed bytes")
	}
	if n := len(sessionStartCommands(t, settingsOf(t, dir))); n != 1 {
		t.Errorf("hook entries after second run = %d, want 1", n)
	}
	if !strings.Contains(out.String(), "unchanged") || strings.Contains(out.String(), "wrote") {
		t.Errorf("second run must say unchanged and not claim a write:\n%s", out.String())
	}
}

// TestSetupPreservesExistingSettings defends "merge, never overwrite": other
// keys and other SessionStart hooks must survive.
func TestSetupPreservesExistingSettings(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := `{"permissions":{"allow":["Bash(ls)"]},"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo hi"}]}],"Stop":[{"hooks":[{"type":"command","command":"echo bye"}]}]}}`
	if err := os.WriteFile(filepath.Join(dir, ".claude", "settings.json"), []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runSetup(&bytes.Buffer{}, dir, setupOptions{}); err != nil {
		t.Fatal(err)
	}

	s := settingsOf(t, dir)
	if _, ok := s["permissions"]; !ok {
		t.Error("permissions key was dropped")
	}
	if _, ok := s["hooks"].(map[string]any)["Stop"]; !ok {
		t.Error("the Stop hook was dropped")
	}
	cmds := sessionStartCommands(t, s)
	if len(cmds) != 2 || cmds[0] != "echo hi" || cmds[1] != setupHookCommand {
		t.Errorf("SessionStart commands = %v, want existing hook kept and ours appended", cmds)
	}
}

// TestSetupDryRunWritesNothing defends --dry-run: no file, no directory, and
// the output says what would happen.
func TestSetupDryRunWritesNothing(t *testing.T) {
	withPlain(t)
	dir := t.TempDir()
	homeOK := homeGuard(t)

	var out bytes.Buffer
	if err := runSetup(&out, dir, setupOptions{dryRun: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".claude")); !os.IsNotExist(err) {
		t.Errorf("dry run created .claude (stat err = %v)", err)
	}
	if !strings.Contains(out.String(), "would write") || strings.Contains(out.String(), "wrote") {
		t.Errorf("dry run output wrong:\n%s", out.String())
	}
	homeOK()
}

// TestSetupDryRunWithExistingSettingsLeavesBytes defends dry-run against an
// existing file that a real run would modify.
func TestSetupDryRunWithExistingSettingsLeavesBytes(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := []byte(`{"model":"x"}`)
	if err := os.WriteFile(p, orig, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runSetup(&bytes.Buffer{}, dir, setupOptions{dryRun: true}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if !bytes.Equal(got, orig) {
		t.Errorf("dry run modified settings: %s", got)
	}
}

// TestSetupRefusesUnparseableSettings defends against clobbering a settings
// file we cannot read: error, file untouched, no skill half-written claim.
func TestSetupRefusesUnparseableSettings(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := []byte(`{ not json`)
	if err := os.WriteFile(p, orig, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runSetup(&bytes.Buffer{}, dir, setupOptions{}); err == nil {
		t.Fatal("expected an error for invalid settings JSON")
	}
	got, _ := os.ReadFile(p)
	if !bytes.Equal(got, orig) {
		t.Errorf("invalid settings were overwritten: %s", got)
	}
}

// TestSetupRefusesWrongShapedHooks defends against a settings file whose
// hooks key has an unexpected type: we must not silently replace it.
func TestSetupRefusesWrongShapedHooks(t *testing.T) {
	for _, body := range []string{`{"hooks":"nope"}`, `{"hooks":{"SessionStart":"nope"}}`, `[]`} {
		dir := t.TempDir()
		p := filepath.Join(dir, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := runSetup(&bytes.Buffer{}, dir, setupOptions{}); err == nil {
			t.Errorf("%s: expected an error", body)
		}
		got, _ := os.ReadFile(p)
		if string(got) != body {
			t.Errorf("%s: file was modified to %s", body, got)
		}
	}
}

// TestSetupRewritesStaleSkill defends the skill staying current: an edited
// skill file is restored and reported as written, not as unchanged.
func TestSetupRewritesStaleSkill(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".claude", "skills", "llm-semantic", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runSetup(&out, dir, setupOptions{}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != setupSkillContent {
		t.Errorf("stale skill not refreshed: %s", got)
	}
}

// TestSetupCmdRegistered defends the wiring: the command exists on the root,
// accepts --dry-run, and runs against the working directory.
func TestSetupCmdRegistered(t *testing.T) {
	dir := newWorkspace(t)
	root := RootCmd()
	// --plain: since epic 27 the default is TOON.
	root.SetArgs([]string{"setup", "--dry-run", "--plain"})
	out := captureStdout(t, func() {
		if err := root.Execute(); err != nil {
			t.Fatalf("setup --dry-run: %v", err)
		}
	})
	if !strings.Contains(out, "would write") {
		t.Errorf("unexpected output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, ".claude")); !os.IsNotExist(err) {
		t.Error("dry run wrote .claude")
	}
}

// TestSetupRefusesNullSettings defends against the legal JSON value null,
// which decodes to a nil map and used to panic on the first assignment.
func TestSetupRefusesNullSettings(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("null"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runSetup(&bytes.Buffer{}, dir, setupOptions{}); err == nil {
		t.Fatal("expected an error for null settings")
	}
	if got, _ := os.ReadFile(p); string(got) != "null" {
		t.Errorf("file modified: %s", got)
	}
}

// TestSetupMergeKeepsLargeIntegers defends "other keys survive" for numbers
// beyond float64 precision, which a plain decode silently rounds.
func TestSetupMergeKeepsLargeIntegers(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(`{"someId": 9007199254740993}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runSetup(&bytes.Buffer{}, dir, setupOptions{}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if !strings.Contains(string(got), "9007199254740993") {
		t.Errorf("large integer was rewritten:\n%s", got)
	}
}

// TestSetupHonoursJSONAndAXI defends the persistent --json/--axi flags: a
// machine consumer must get parseable output, not the plain-text lines.
func TestSetupHonoursJSONAndAXI(t *testing.T) {
	for _, mode := range []string{"json", "axi"} {
		dir := newWorkspace(t)
		root := RootCmd()
		root.SetArgs([]string{"setup", "--dry-run", "--" + mode})
		out := captureStdout(t, func() {
			if err := root.Execute(); err != nil {
				t.Fatalf("setup --%s: %v", mode, err)
			}
		})
		if strings.Contains(out, "would write .claude") {
			t.Errorf("--%s printed plain text:\n%s", mode, out)
		}
		if !strings.Contains(out, "would_write") {
			t.Errorf("--%s output lacks the status:\n%s", mode, out)
		}
		if mode == "json" {
			var v []map[string]string
			// Five files: two each for Claude Code and Codex, one for OpenCode.
			if err := json.Unmarshal([]byte(out), &v); err != nil || len(v) != 5 {
				t.Errorf("not a 5-element JSON array: %v\n%s", err, out)
			}
		}
		if _, err := os.Stat(filepath.Join(dir, ".claude")); !os.IsNotExist(err) {
			t.Error("dry run wrote .claude")
		}
		GlobalAXIOutput, GlobalJSONOutput = false, false
	}
}

// TestSetupHookToleratesAMissingIndex defends the hook command shape: a bare
// `llm-semantic` exits non-zero in a directory with no index (by design), so
// Claude Code showed a hook error in every un-indexed project. The hook must
// ask for index-status and tolerate its exit code, not the bare command.
// The expected command is the literal a session will run, not the constant
// the code wrote, so a wrong constant fails here.
func TestSetupHookToleratesAMissingIndex(t *testing.T) {
	withPlain(t)
	dir := t.TempDir()

	var out bytes.Buffer
	if err := runSetup(&out, dir, setupOptions{}); err != nil {
		t.Fatalf("runSetup: %v", err)
	}

	cmds := sessionStartCommands(t, settingsOf(t, dir))
	if len(cmds) != 1 {
		t.Fatalf("SessionStart commands = %v, want one", cmds)
	}
	if cmds[0] != "llm-semantic index-status || true" {
		t.Errorf("SessionStart command = %q, want the literal index-status hook", cmds[0])
	}
	if !strings.Contains(out.String(), "wrote .claude") {
		t.Errorf("output does not say the settings were written:\n%s", out.String())
	}
}

// TestSetupMigratesLegacyHookInPlace defends the upgrade path: a settings
// file written by an earlier setup holds the bare `llm-semantic` command,
// and a new setup must rewrite that entry to the tolerant hook, not append a
// second one and not leave the bare command behind.
func TestSetupMigratesLegacyHookInPlace(t *testing.T) {
	withPlain(t)
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := `{"model": "opus", "hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "llm-semantic"}]}]}}`
	if err := os.WriteFile(settingsPath, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runSetup(&out, dir, setupOptions{}); err != nil {
		t.Fatalf("runSetup: %v", err)
	}

	cmds := sessionStartCommands(t, settingsOf(t, dir))
	if len(cmds) != 1 {
		t.Fatalf("SessionStart commands = %v, want exactly one", cmds)
	}
	if cmds[0] != "llm-semantic index-status || true" {
		t.Errorf("legacy hook not upgraded: commands = %v", cmds)
	}
	for _, c := range cmds {
		if c == "llm-semantic" {
			t.Errorf("bare legacy command left in place: %v", cmds)
		}
	}
	settings := settingsOf(t, dir)
	if m, _ := settings["model"].(string); m != "opus" {
		t.Errorf("other settings keys were lost: %v", settings)
	}
	if !strings.Contains(out.String(), "wrote "+filepath.Join(".claude", "settings.json")) {
		t.Errorf("output does not say the settings were written:\n%s", out.String())
	}

	// A second run must see its own hook and report unchanged.
	var out2 bytes.Buffer
	if err := runSetup(&out2, dir, setupOptions{}); err != nil {
		t.Fatalf("second runSetup: %v", err)
	}
	if !strings.Contains(out2.String(), "unchanged") || strings.Contains(out2.String(), "wrote "+filepath.Join(".claude", "settings.json")) {
		t.Errorf("second run must report the settings unchanged:\n%s", out2.String())
	}
	if cmds2 := sessionStartCommands(t, settingsOf(t, dir)); len(cmds2) != 1 {
		t.Errorf("second run changed the hook list: %v", cmds2)
	}
}
