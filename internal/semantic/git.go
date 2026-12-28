package semantic

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// gitChangedFiles returns files changed (added/modified) and deleted since gitRef.
// Paths are returned relative to rootPath.
func gitChangedFiles(rootPath, gitRef string) (changed, deleted []string, err error) {
	if strings.HasPrefix(gitRef, "-") {
		return nil, nil, fmt.Errorf("%w: %q", errFlagLikeRef, gitRef)
	}

	// git diff --name-status <ref> HEAD
	cmd := exec.Command("git", "diff", "--name-status", gitRef, "HEAD")
	cmd.Dir = rootPath

	out, err := cmd.Output()
	if err != nil {
		return nil, nil, err
	}

	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}

		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}

		status := parts[0]
		relPath := parts[1]

		// Handle renames (R100\told\tnew) — status field can be like "R100"
		if strings.HasPrefix(status, "R") {
			renameParts := strings.SplitN(relPath, "\t", 2)
			if len(renameParts) == 2 {
				deleted = append(deleted, filepath.FromSlash(renameParts[0]))
				changed = append(changed, filepath.FromSlash(renameParts[1]))
			}
			continue
		}

		path := filepath.FromSlash(relPath)
		switch status {
		case "D":
			deleted = append(deleted, path)
		case "A", "M":
			changed = append(changed, path)
		}
	}

	return changed, deleted, nil
}

// IsGitRepo checks if the given path is inside a git repository.
func IsGitRepo(path string) bool {
	cmd := exec.Command("git", "rev-parse", "--is-inside-work-tree")
	cmd.Dir = path
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// GitRepoRoot returns the root of the git repository containing path.
func GitRepoRoot(path string) (string, error) {
	cmd := exec.Command("git", "rev-parse", "--show-toplevel")
	cmd.Dir = path
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// gitResolveCommit resolves rev to a full commit hash in the repository containing dir.
func gitResolveCommit(dir, rev string) (string, error) {
	if strings.HasPrefix(rev, "-") {
		return "", fmt.Errorf("%w: %q", errFlagLikeRef, rev)
	}
	cmd := exec.Command("git", "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// errFlagLikeRef is returned for a ref starting with "-", which git would
// parse as an option rather than a revision.
var errFlagLikeRef = errors.New("git ref must not start with '-'")

// HistorySymbol identifies the indexed chunk range whose git history is read.
type HistorySymbol struct {
	Sym       string
	Name      string
	FilePath  string
	StartLine int
	EndLine   int
}

// FixCommit is a commit whose subject records a fix, bug or revert.
type FixCommit struct {
	Hash    string `json:"hash"`
	Subject string `json:"subject"`
}

// SymbolHistory reports commits touching one indexed symbol's line range.
type SymbolHistory struct {
	Name       string      `json:"name"`
	File       string      `json:"file"`
	Line       int         `json:"line"`
	Commits    int         `json:"commits"`
	FixCommits []FixCommit `json:"fix_commits"`
	Sym        string      `json:"sym,omitempty"`
}

// GitHistory is a complete history answer or one explicit failure status.
type GitHistory struct {
	Status    string          `json:"status"`
	Symbols   []SymbolHistory `json:"symbols"`
	Detail    string          `json:"detail,omitempty"`
	Truncated bool            `json:"truncated"`
	Omitted   int             `json:"omitted"`
}

var (
	gitHistoryTimeout           = 5 * time.Second
	gitHistoryCollectionTimeout = 30 * time.Second
	fixCommitSubject            = regexp.MustCompile(`(?i)\b(fix(es|ed)?|bugs?|bugfix|revert(s|ed)?)\b`)
)

// CollectGitHistory reads each symbol's history with bounded git log -L calls
// under one deadline for the complete collection.
func CollectGitHistory(ctx context.Context, dir string, symbols []HistorySymbol) GitHistory {
	ctx, cancel := context.WithTimeout(ctx, gitHistoryCollectionTimeout)
	defer cancel()
	root, status, err := gitHistoryRoot(ctx, dir)
	if err != nil {
		history := GitHistory{Status: status, Detail: err.Error()}
		if status == "timeout" {
			history.Omitted = len(symbols)
			history.Truncated = history.Omitted > 0
		}
		return history
	}
	if status != "ok" {
		return GitHistory{Status: status}
	}
	history := GitHistory{Status: "ok", Symbols: make([]SymbolHistory, 0, len(symbols))}
	for i, symbol := range symbols {
		path, err := historyRepoPath(root, dir, symbol.FilePath)
		if err != nil {
			return GitHistory{Status: "git_failed", Detail: err.Error()}
		}
		entry, status, err := collectSymbolHistory(ctx, root, path, symbol)
		if err != nil {
			if status == "timeout" {
				history.Status = status
				history.Detail = err.Error()
				history.Omitted = len(symbols) - i
				history.Truncated = history.Omitted > 0
				return history
			}
			return GitHistory{Status: status, Detail: err.Error()}
		}
		history.Symbols = append(history.Symbols, entry)
	}
	return history
}

func gitHistoryRoot(ctx context.Context, dir string) (string, string, error) {
	out, status, err := runGitHistory(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		if status == "timeout" {
			return "", status, fmt.Errorf("git repository lookup timed out: %w", err)
		}
		if notGitRepository(out) {
			return "", "not_a_git_repo", nil
		}
		if detail := strings.TrimSpace(out); detail != "" {
			err = fmt.Errorf("%w: %s", err, detail)
		}
		return "", status, fmt.Errorf("git repository lookup failed: %w", err)
	}
	if status != "ok" {
		return "", status, nil
	}
	return strings.TrimSpace(out), "ok", nil
}

// notGitRepositoryMessage matches git's own refusal, not a path that contains the words.
var notGitRepositoryMessage = regexp.MustCompile(`(?m)^fatal: not a git repository`)

// notGitRepository reports whether a failed git command said that its directory is not
// in a repository, as opposed to git being unable to answer. The command must come from
// gitCommand, which keeps the message in English.
func notGitRepository(output string) bool {
	return notGitRepositoryMessage.MatchString(output)
}

// gitCommand prepares git in dir with untranslated messages, so they can be matched.
func gitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.WaitDelay = 100 * time.Millisecond
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	return cmd
}

func runGitHistory(ctx context.Context, dir string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitHistoryTimeout)
	defer cancel()
	out, err := gitCommand(ctx, dir, args...).CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return string(out), "timeout", context.DeadlineExceeded
	}
	if err != nil {
		return string(out), "git_failed", err
	}
	return string(out), "ok", nil
}

func historyRepoPath(root, dir, path string) (string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve history path %q: %w", path, err)
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("history path %q is outside git repository %q", path, root)
	}
	return filepath.ToSlash(rel), nil
}

func collectSymbolHistory(ctx context.Context, root, path string, symbol HistorySymbol) (SymbolHistory, string, error) {
	entry := SymbolHistory{
		Name: symbol.Name, File: symbol.FilePath, Line: symbol.StartLine,
		Sym: symbol.Sym, FixCommits: make([]FixCommit, 0),
	}
	rangeArg := fmt.Sprintf("%d,%d:%s", symbol.StartLine, symbol.EndLine, path)
	out, status, err := runGitHistory(ctx, root, "log", "--no-patch", "--format=%H%x00%s", "-L", rangeArg, "--")
	if err != nil {
		detail := strings.TrimSpace(out)
		if status == "timeout" {
			if ctx.Err() == context.DeadlineExceeded {
				return SymbolHistory{}, status, fmt.Errorf("git history collection for %s timed out: %w", symbol.FilePath, context.DeadlineExceeded)
			}
			return SymbolHistory{}, status, fmt.Errorf("git log -L for %s timed out after %s", symbol.FilePath, gitHistoryTimeout)
		}
		if detail != "" {
			detail = ": " + detail
		}
		return SymbolHistory{}, status, fmt.Errorf("git log -L for %s failed: %w%s", symbol.FilePath, err, detail)
	}
	for _, line := range strings.Split(out, "\n") {
		hash, subject, ok := strings.Cut(line, "\x00")
		if !ok || !historyCommitHash(hash) {
			continue
		}
		entry.Commits++
		if len(entry.FixCommits) < 3 && fixCommitSubject.MatchString(subject) {
			entry.FixCommits = append(entry.FixCommits, FixCommit{Hash: hash, Subject: subject})
		}
	}
	return entry, "ok", nil
}

func historyCommitHash(hash string) bool {
	if len(hash) != 40 && len(hash) != 64 {
		return false
	}
	for _, r := range hash {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
