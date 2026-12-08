//go:build linux

package benchmarks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
)

// The index cost comparison times two llm-semantic builds indexing the same
// file selection, and reads each index's peak memory from the kernel. It is
// Linux-only because ru_maxrss is in KiB there and in bytes on macOS. Its
// output goes to a scratch directory under its own file names, so the
// published results-performance.* are never touched.
const (
	IndexCostJSONFile    = "index-cost.json"
	IndexCostResultsFile = "index-cost.md"
)

// IndexCostExtensions is, per language, the file extensions its chunker
// registers: the parse-errors table for the eleven tree-sitter languages,
// plus Go, the control.
var IndexCostExtensions = map[string][]string{
	"go":         {"go"},
	"python":     {"py", "pyw", "pyi"},
	"typescript": {"ts", "tsx", "mts", "cts"},
	"javascript": {"js", "jsx", "mjs", "cjs"},
	"rust":       {"rs"},
	"java":       {"java"},
	"csharp":     {"cs"},
	"kotlin":     {"kt", "kts"},
	"php":        {"php", "phtml", "php5", "php7"},
	"ruby":       {"rb"},
	"c":          {"c"},
	"cpp":        {"cpp", "cxx", "cc", "hpp", "hxx", "hh", "h"},
}

// IndexCostCorpus is one language's corpus root. Exclude names selected
// files (root-relative, slash-separated) that neither build indexes; each is
// recorded in the results, and one outside the selection is an error.
type IndexCostCorpus struct {
	Language string
	Root     string
	Exclude  []string
}

// IndexCostVersion is one build's measurements over one selection. WallNS
// and MaxRSSKiB hold one figure per measured run; warmup runs are not kept.
// The counts are what every run of this build reported, identically.
type IndexCostVersion struct {
	CLI       string  `json:"cli"`
	Version   string  `json:"version"`
	WallNS    []int64 `json:"wall_ns"`
	MaxRSSKiB []int64 `json:"max_rss_kib"`
	Files     int     `json:"files"`
	Chunks    int     `json:"chunks"`
	Fallback  int     `json:"fallback"`
}

// IndexCostLanguage is the old and new measurements of one language.
type IndexCostLanguage struct {
	Language   string           `json:"language"`
	Root       string           `json:"root"`
	Selected   int              `json:"selected"`
	ListSHA256 string           `json:"list_sha256"`
	Excluded   []string         `json:"excluded,omitempty"`
	Old        IndexCostVersion `json:"old"`
	New        IndexCostVersion `json:"new"`
}

// IndexCostResults is the whole of index-cost.json.
type IndexCostResults struct {
	Date       string              `json:"date"`
	Machine    Machine             `json:"machine"`
	GOMAXPROCS string              `json:"gomaxprocs"`
	Embedder   PerfEmbedder        `json:"embedder"`
	Limit      int                 `json:"limit"`
	Warmup     int                 `json:"warmup"`
	Runs       int                 `json:"runs"`
	Languages  []IndexCostLanguage `json:"languages"`
}

// IndexCostConfig drives MeasureIndexCost.
type IndexCostConfig struct {
	OldCLI, NewCLI string // the two llm-semantic builds
	OutDir         string // scratch directory for the JSON and the table
	Corpora        []IndexCostCorpus
	Limit          int           // files selected per language
	Warmup, Runs   int           // per version and language
	Latency        time.Duration // the fake embedder's wait per request
	Now            func() time.Time
	Machine        func() (Machine, error)
	Log            func(string)
	// SysUsage reads a finished child's resource usage; nil means
	// (*os.ProcessState).SysUsage. Tests replace it to prove a missing
	// usage fails the run.
	SysUsage func(*os.ProcessState) any
}

// SelectIndexFiles applies the parse-errors selection rule: regular files
// under root whose extension (case-sensitive) is in exts, as slash-separated
// root-relative paths, sorted bytewise, the first limit of them.
func SelectIndexFiles(root string, exts []string, limit int) ([]string, error) {
	want := make(map[string]bool, len(exts))
	for _, e := range exts {
		want[e] = true
	}
	var rel []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !want[strings.TrimPrefix(filepath.Ext(p), ".")] {
			return nil
		}
		r, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = append(rel, filepath.ToSlash(r))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(rel)
	if len(rel) > limit {
		rel = rel[:limit]
	}
	return rel, nil
}

// ListHash is the hex SHA-256 of the newline-joined paths, the hash
// parse-errors prints for its file list.
func ListHash(paths []string) string {
	sum := sha256.Sum256([]byte(strings.Join(paths, "\n")))
	return hex.EncodeToString(sum[:])
}

// CopySelection copies each selected file from root to the same relative
// path under dst, so both builds index exactly the selection and nothing
// beside it.
func CopySelection(root, dst string, rel []string) error {
	for _, r := range rel {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(r)))
		if err != nil {
			return err
		}
		to := filepath.Join(dst, filepath.FromSlash(r))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(to, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// applyExclusions removes each excluded path from rel. Excluding a path
// that is not in rel is an error, so a mistyped path cannot pass for an
// exclusion that happened.
func applyExclusions(rel, exclude []string) ([]string, error) {
	drop := make(map[string]bool, len(exclude))
	for _, e := range exclude {
		drop[e] = true
	}
	var keep []string
	for _, r := range rel {
		if drop[r] {
			delete(drop, r)
			continue
		}
		keep = append(keep, r)
	}
	if len(drop) > 0 {
		var missing []string
		for e := range drop {
			missing = append(missing, e)
		}
		sort.Strings(missing)
		return nil, fmt.Errorf("excluded paths are not in the selection: %s", strings.Join(missing, ", "))
	}
	return keep, nil
}

// childRun is one finished child process.
type childRun struct {
	Wall      time.Duration
	MaxRSSKiB int64
	Stdout    []byte
}

// maxRSSKiB reads the peak resident set from a child's resource usage. A
// missing usage or a zero peak is an error: memory was not measured.
func maxRSSKiB(usage any) (int64, error) {
	ru, ok := usage.(*syscall.Rusage)
	if !ok || ru == nil {
		return 0, fmt.Errorf("child reported no resource usage (%T); peak memory was not measured", usage)
	}
	if ru.Maxrss <= 0 {
		return 0, fmt.Errorf("child resource usage holds a peak RSS of %d KiB; peak memory was not measured", ru.Maxrss)
	}
	return ru.Maxrss, nil
}

// measureChild runs cli once, timing it from start to exit, then reads its
// peak RSS through usage. A non-zero exit or a missing usage is an error,
// never a measurement.
func measureChild(ctx context.Context, cli, dir string, args []string, usage func(*os.ProcessState) any) (childRun, error) {
	cmd := exec.CommandContext(ctx, cli, args...)
	cmd.Dir = dir
	cmd.Env = childEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return childRun{}, err
	}
	err := cmd.Wait()
	wall := time.Since(start)
	if err != nil {
		return childRun{}, fmt.Errorf("%s %s: %w: %s", cli, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	kib, err := maxRSSKiB(usage(cmd.ProcessState))
	if err != nil {
		return childRun{}, fmt.Errorf("%s %s: %w", cli, strings.Join(args, " "), err)
	}
	return childRun{Wall: wall, MaxRSSKiB: kib, Stdout: stdout.Bytes()}, nil
}

// indexCounts is what one index run reported about its input.
type indexCounts struct {
	Files, Chunks, Fallback int
}

// parseIndexCounts reads an `index --json` result. A run that skipped or
// failed files, indexed nothing, or reported no fallback count did not
// index the selection, so it is an error.
func parseIndexCounts(out []byte) (indexCounts, error) {
	var res struct {
		FilesProcessed int      `json:"files_processed"`
		FilesSkipped   int      `json:"files_skipped"`
		ChunksCreated  int      `json:"chunks_created"`
		FilesFallback  *int     `json:"files_fallback"`
		Errors         []string `json:"errors"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return indexCounts{}, fmt.Errorf("index output is not JSON: %w", err)
	}
	switch {
	case len(res.Errors) > 0 || res.FilesSkipped > 0:
		return indexCounts{}, fmt.Errorf("index skipped %d files with errors: %v", res.FilesSkipped, res.Errors)
	case res.FilesProcessed == 0:
		return indexCounts{}, errors.New("index processed no files")
	case res.ChunksCreated == 0:
		return indexCounts{}, errors.New("index created no chunks")
	case res.FilesFallback == nil:
		return indexCounts{}, errors.New("index output has no files_fallback count")
	}
	return indexCounts{res.FilesProcessed, res.ChunksCreated, *res.FilesFallback}, nil
}

// measureVersion runs warmup+runs full indexes of corpus with one build,
// each into an emptied indexDir, and keeps the measured runs.
func measureVersion(ctx context.Context, cfg IndexCostConfig, label, cli, corpus, indexDir, work string, plumbing []string) (IndexCostVersion, error) {
	v := IndexCostVersion{CLI: cli}
	ver, err := measureChild(ctx, cli, work, []string{"--version"}, cfg.SysUsage)
	if err != nil {
		return v, fmt.Errorf("%s: %w", label, err)
	}
	if v.Version = strings.TrimSpace(string(ver.Stdout)); v.Version == "" {
		return v, fmt.Errorf("%s: --version printed nothing", label)
	}
	args := append([]string{"index", corpus, "--json", "--index-dir", indexDir}, plumbing...)
	var first indexCounts
	for i := 0; i < cfg.Warmup+cfg.Runs; i++ {
		if err := os.RemoveAll(indexDir); err != nil {
			return v, err
		}
		run, err := measureChild(ctx, cli, work, args, cfg.SysUsage)
		if err != nil {
			return v, fmt.Errorf("%s run %d: %w", label, i+1, err)
		}
		counts, err := parseIndexCounts(run.Stdout)
		if err != nil {
			return v, fmt.Errorf("%s run %d: %w", label, i+1, err)
		}
		if i == 0 {
			first = counts
		} else if counts != first {
			return v, fmt.Errorf("%s run %d indexed %+v, run 1 %+v; the same input must give the same counts", label, i+1, counts, first)
		}
		if i >= cfg.Warmup {
			v.WallNS = append(v.WallNS, run.Wall.Nanoseconds())
			v.MaxRSSKiB = append(v.MaxRSSKiB, run.MaxRSSKiB)
		}
	}
	if len(v.WallNS) == 0 {
		return v, fmt.Errorf("%s recorded zero measured runs", label)
	}
	v.Files, v.Chunks, v.Fallback = first.Files, first.Chunks, first.Fallback
	return v, nil
}

// MeasureIndexCost compares the two builds over every corpus. It returns an
// error for any run that failed, went unmeasured, or did not index the same
// files as the other build.
func MeasureIndexCost(ctx context.Context, cfg IndexCostConfig) (*IndexCostResults, error) {
	if cfg.SysUsage == nil {
		cfg.SysUsage = (*os.ProcessState).SysUsage
	}
	if cfg.Runs <= 0 || cfg.Warmup < 0 || cfg.Limit <= 0 {
		return nil, fmt.Errorf("need runs > 0, warmup >= 0 and limit > 0; got %d, %d, %d", cfg.Runs, cfg.Warmup, cfg.Limit)
	}
	if len(cfg.Corpora) == 0 {
		return nil, errors.New("no corpora to measure")
	}
	machine, err := cfg.Machine()
	if err != nil {
		return nil, err
	}
	for _, p := range []*string{&cfg.OldCLI, &cfg.NewCLI} {
		if *p, err = filepath.Abs(*p); err != nil {
			return nil, err
		}
	}
	if cfg.OldCLI == cfg.NewCLI {
		return nil, fmt.Errorf("old and new are the same binary, %s", cfg.OldCLI)
	}
	tmp, err := os.MkdirTemp("", "llm-semantic-index-cost-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: LatencyEmbedder{Latency: cfg.Latency, Next: HashEmbedder{Dims: PerfDims}}}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	plumbing := []string{"--api-url", "http://" + ln.Addr().String(), "--model", perfModel, "--storage", "sqlite"}

	gomaxprocs := os.Getenv("GOMAXPROCS")
	if gomaxprocs == "" {
		gomaxprocs = fmt.Sprintf("unset (Go default: %d)", runtime.NumCPU())
	}
	r := &IndexCostResults{
		Date: cfg.Now().UTC().Format("2006-01-02"), Machine: machine, GOMAXPROCS: gomaxprocs,
		Embedder: PerfEmbedder{LatencyMicros: cfg.Latency.Microseconds(), Dims: PerfDims},
		Limit:    cfg.Limit, Warmup: cfg.Warmup, Runs: cfg.Runs,
	}
	for _, c := range cfg.Corpora {
		exts, ok := IndexCostExtensions[c.Language]
		if !ok {
			return nil, fmt.Errorf("unknown language %q", c.Language)
		}
		root, err := filepath.Abs(c.Root)
		if err != nil {
			return nil, err
		}
		rel, err := SelectIndexFiles(root, exts, cfg.Limit)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.Language, err)
		}
		if len(rel) == 0 {
			return nil, fmt.Errorf("%s: no files with extensions %s under %s", c.Language, strings.Join(exts, ", "), root)
		}
		base := filepath.Join(tmp, c.Language)
		corpus, work := filepath.Join(base, "corpus"), filepath.Join(base, "work")
		keep, err := applyExclusions(rel, c.Exclude)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.Language, err)
		}
		if len(keep) == 0 {
			return nil, fmt.Errorf("%s: every selected file is excluded", c.Language)
		}
		if err := CopySelection(root, corpus, keep); err != nil {
			return nil, fmt.Errorf("%s: %w", c.Language, err)
		}
		if err := os.MkdirAll(work, 0o755); err != nil {
			return nil, err
		}
		l := IndexCostLanguage{Language: c.Language, Root: root, Selected: len(rel), ListSHA256: ListHash(rel)}
		if len(keep) < len(rel) {
			kept := make(map[string]bool, len(keep))
			for _, k := range keep {
				kept[k] = true
			}
			for _, r := range rel {
				if !kept[r] {
					l.Excluded = append(l.Excluded, r)
				}
			}
		}
		cfg.Log(fmt.Sprintf("%s: %d files, %d warmup + %d runs per version", c.Language, len(rel), cfg.Warmup, cfg.Runs))
		if l.Old, err = measureVersion(ctx, cfg, c.Language+" old", cfg.OldCLI, corpus, filepath.Join(base, "index-old"), work, plumbing); err != nil {
			return nil, err
		}
		if l.New, err = measureVersion(ctx, cfg, c.Language+" new", cfg.NewCLI, corpus, filepath.Join(base, "index-new"), work, plumbing); err != nil {
			return nil, err
		}
		if l.Old.Version == l.New.Version {
			return nil, fmt.Errorf("old and new both report version %q; this would compare a build with itself", l.Old.Version)
		}
		if l.Old.Files != l.New.Files {
			return nil, fmt.Errorf("%s: old indexed %d files, new %d, from the same %d selected; their costs are not comparable", c.Language, l.Old.Files, l.New.Files, len(rel))
		}
		r.Languages = append(r.Languages, l)
	}
	return r, nil
}

// medianMS is the median of ns in milliseconds.
func medianMS(ns []int64) float64 {
	_, med, _, _ := stats(ns)
	return med
}

func maxKiB(kib []int64) int64 {
	var m int64
	for _, v := range kib {
		m = max(m, v)
	}
	return m
}

func pctChange(old, new float64) string {
	return fmt.Sprintf("%+.1f%%", (new-old)/old*100)
}

// RenderIndexCost formats the comparison table. Every figure in it comes
// from r.
func RenderIndexCost(r *IndexCostResults) string {
	var b strings.Builder
	b.WriteString("# Index cost: old vs new\n\n")
	fmt.Fprintf(&b, "- **Date:** %s\n", r.Date)
	fmt.Fprintf(&b, "- **Machine:** %s, %d threads, %.1f GiB RAM, %s, kernel %s; GOMAXPROCS %s\n",
		r.Machine.CPU, r.Machine.Threads, float64(r.Machine.RAMBytes)/(1<<30), r.Machine.OS, r.Machine.Kernel, r.GOMAXPROCS)
	fmt.Fprintf(&b, "- **Method:** per language, the bytewise-first %d files (parse-errors rule), less any listed exclusion, are copied to a scratch corpus; each version runs %d warmup and %d measured full `index --json` runs, each into its own emptied SQLite index directory, with the same flags. Wall time is from process start to exit; peak RSS is the child's `ru_maxrss` after `Wait`. Medians are over the measured runs; max RSS is the largest measured run.\n",
		r.Limit, r.Warmup, r.Runs)
	fmt.Fprintf(&b, "- **Embeddings:** loopback fake waiting %.1f ms per request, %d-dimension hash vectors.\n",
		float64(r.Embedder.LatencyMicros)/1000, r.Embedder.Dims)
	if len(r.Languages) > 0 {
		fmt.Fprintf(&b, "- **Old:** `%s`\n- **New:** `%s`\n", r.Languages[0].Old.Version, r.Languages[0].New.Version)
	}
	b.WriteString("\nOld / new in each pair.\n\n")
	b.WriteString("| Language | Selected | Files | Chunks | Fallback | Median wall (ms) | Wall change | Max RSS (MiB) | RSS change | File list SHA-256 |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---|\n")
	var excluded []string
	for _, l := range r.Languages {
		selected := fmt.Sprint(l.Selected)
		if len(l.Excluded) > 0 {
			selected = fmt.Sprintf("%d (%d excluded)", l.Selected, len(l.Excluded))
			for _, e := range l.Excluded {
				excluded = append(excluded, fmt.Sprintf("- %s: `%s`", l.Language, e))
			}
		}
		ow, nw := medianMS(l.Old.WallNS), medianMS(l.New.WallNS)
		or, nr := float64(maxKiB(l.Old.MaxRSSKiB))/1024, float64(maxKiB(l.New.MaxRSSKiB))/1024
		fmt.Fprintf(&b, "| %s | %s | %d / %d | %d / %d | %d / %d | %.1f / %.1f | %s | %.1f / %.1f | %s | `%s` |\n",
			l.Language, selected, l.Old.Files, l.New.Files, l.Old.Chunks, l.New.Chunks, l.Old.Fallback, l.New.Fallback,
			ow, nw, pctChange(ow, nw), or, nr, pctChange(or, nr), l.ListSHA256)
	}
	if len(excluded) > 0 {
		b.WriteString("\nExcluded from both builds' input (the hash covers the full selection):\n\n")
		b.WriteString(strings.Join(excluded, "\n") + "\n")
	}
	return b.String()
}

// ReadIndexCost reads index-cost.json.
func ReadIndexCost(path string) (*IndexCostResults, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var r IndexCostResults
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &r, nil
}

// RunIndexCost measures, then writes index-cost.json and the table rendered
// from it to cfg.OutDir. A failed measurement writes neither file.
func RunIndexCost(ctx context.Context, cfg IndexCostConfig, w io.Writer) error {
	r, err := MeasureIndexCost(ctx, cfg)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	md := RenderIndexCost(r)
	if err := os.WriteFile(filepath.Join(cfg.OutDir, IndexCostJSONFile), append(data, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(cfg.OutDir, IndexCostResultsFile), []byte(md), 0o644); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(w, "%s\nwrote %s and %s in %s\n", md, IndexCostJSONFile, IndexCostResultsFile, cfg.OutDir)
	return nil
}
