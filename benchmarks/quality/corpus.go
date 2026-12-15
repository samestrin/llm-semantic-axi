package quality

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/samestrin/llm-semantic-axi/v2/benchmarks"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic/commands"
)

// CorpusCommit is the commit of this repository the labels are written
// against: the same pin the token benchmark indexes.
const CorpusCommit = benchmarks.PinnedCommit

// git runs git in dir and returns its trimmed stdout.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(out.String()), nil
}

// Checkout checks commit of the repository at repo out into a detached
// worktree at dir, the way benchmarks.Generate does, and returns the function
// that removes it. A clone without the commit (a shallow CI checkout) is an
// error that says so, not a smaller corpus.
func Checkout(ctx context.Context, repo, commit, dir string) (remove func() error, err error) {
	if _, err := git(ctx, repo, "cat-file", "-e", commit+"^{commit}"); err != nil {
		return nil, fmt.Errorf("commit %s is not in %s; fetch the full history (git fetch --unshallow): %w", commit, repo, err)
	}
	if _, err := git(ctx, repo, "worktree", "add", "--detach", dir, commit); err != nil {
		return nil, err
	}
	return func() error {
		_, err := git(context.Background(), repo, "worktree", "remove", "--force", dir)
		return err
	}, nil
}

// embedder is a local stand-in for the embedding endpoint. Label resolution
// reads chunk boundaries, which no embedding changes.
type embedder struct{ h benchmarks.HashEmbedder }

func (e embedder) Embed(_ context.Context, text string) ([]float32, error) {
	v := e.h.Vector(text)
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = float32(x)
	}
	return out, nil
}

func (e embedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i], _ = e.Embed(ctx, t)
	}
	return out, nil
}

func (e embedder) Dimensions() int { return e.h.Dims }
func (e embedder) Model() string   { return fmt.Sprintf("hash-%d", e.h.Dims) }

// Index indexes the corpus at root into a sqlite index at dbPath with every
// chunker the CLI registers and the CLI's default index options, and returns
// every stored chunk with its file path made relative to root. It fails on an
// index that stored nothing.
func Index(ctx context.Context, root, dbPath string) ([]semantic.Chunk, error) {
	return IndexWithEmbedder(ctx, root, dbPath, embedder{benchmarks.HashEmbedder{Dims: 64}})
}

// IndexWithEmbedder indexes the corpus using emb, preserving the indexer's exact
// enrichment and batching so an HTTP cache sees the production embedding inputs.
func IndexWithEmbedder(ctx context.Context, root, dbPath string, emb semantic.EmbedderInterface) ([]semantic.Chunk, error) {
	return indexWithOptions(ctx, root, dbPath, emb, semantic.IndexOptions{OverlapLines: 3, IncludeParentContext: true})
}

// closeIndex closes the index indexWithOptions wrote, a variable so a test can
// make the close fail.
var closeIndex = (*semantic.SQLiteStorage).Close

func indexWithOptions(ctx context.Context, root, dbPath string, emb semantic.EmbedderInterface, opts semantic.IndexOptions) (_ []semantic.Chunk, err error) {
	storage, err := semantic.NewSQLiteStorage(dbPath, emb.Dimensions())
	if err != nil {
		return nil, err
	}
	// The index was written, and RunModes searches it after this returns, so
	// a failed close is a failed index.
	defer func() {
		if closeErr := closeIndex(storage); err == nil && closeErr != nil {
			err = fmt.Errorf("close index %s: %w", dbPath, closeErr)
		}
	}()
	factory := semantic.NewChunkerFactory()
	commands.RegisterAllChunkers(factory)
	mgr := semantic.NewIndexManager(storage, emb, factory)
	res, err := mgr.Index(ctx, root, opts)
	if err != nil {
		return nil, err
	}
	if res.FilesSkipped > 0 {
		return nil, fmt.Errorf("index of %s skipped %d files: %v", root, res.FilesSkipped, res.Errors)
	}
	chunks, err := storage.List(ctx, semantic.ListOptions{})
	if err != nil {
		return nil, err
	}
	if len(chunks) == 0 {
		return nil, fmt.Errorf("index of %s stored no chunks", root)
	}
	// The index manager stores chunk paths under root exactly as given.
	for i := range chunks {
		rel, err := filepath.Rel(root, chunks[i].FilePath)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("chunk %s is outside the corpus %s", chunks[i].FilePath, root)
		}
		chunks[i].FilePath = filepath.ToSlash(rel)
	}
	return chunks, nil
}

// Resolve returns, for one label, the chunks it names: same corpus-relative
// file, same symbol name, same start line. A sound label names exactly one.
func Resolve(chunks []semantic.Chunk, l Label) []semantic.Chunk {
	var out []semantic.Chunk
	for _, c := range chunks {
		if c.FilePath == l.File && c.Name == l.Symbol && c.StartLine == l.Line {
			out = append(out, c)
		}
	}
	return out
}

// CheckLabels resolves every label of every row and returns one problem per
// label that names no chunk or more than one.
func CheckLabels(set *QuerySet, chunks []semantic.Chunk) []string {
	var problems []string
	for _, r := range set.Queries {
		for _, l := range r.Labels {
			switch got := Resolve(chunks, l); len(got) {
			case 1:
			case 0:
				problems = append(problems, fmt.Sprintf("%s: label %s names no chunk", r.ID, l))
			default:
				problems = append(problems, fmt.Sprintf("%s: label %s names %d chunks", r.ID, l, len(got)))
			}
		}
	}
	return problems
}

// RepoRoot is the top of the repository holding dir.
func RepoRoot(ctx context.Context, dir string) (string, error) {
	return git(ctx, dir, "rev-parse", "--show-toplevel")
}
