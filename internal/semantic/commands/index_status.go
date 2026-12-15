package commands

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/spf13/cobra"
)

// indexStatusJSON represents the JSON output structure for index-status command
type indexStatusJSON struct {
	Indexed      bool                          `json:"indexed"`
	Storage      string                        `json:"storage"`
	FilesIndexed int                           `json:"files_indexed"`
	ChunksTotal  int                           `json:"chunks_total"`
	LastUpdated  string                        `json:"last_updated"`
	Path         string                        `json:"path,omitempty"`        // Only for sqlite
	Collection   string                        `json:"collection,omitempty"`  // Only for qdrant
	Calibration  *semantic.CalibrationMetadata `json:"calibration,omitempty"` // Optional
	// FilesFallback counts the files chunked as text windows, with the same keys
	// index --json uses. Absent when the backend keeps no such record, so it
	// never reads as zero.
	FilesFallback              *int     `json:"files_fallback,omitempty"`
	FallbackFiles              []string `json:"fallback_files,omitempty"`
	FallbackParseBudgetFiles   []string `json:"fallback_parse_budget_files,omitempty"`
	FallbackChunkerFailedFiles []string `json:"fallback_chunker_failed_files,omitempty"`
	// RebuildRequired is set when the index was built by another chunking version,
	// which only a forced rebuild replaces. Absent when the versions match.
	RebuildRequired *rebuildRequired `json:"rebuild_required,omitempty"`
}

// rebuildRequired says why the index must be rebuilt, and with what.
type rebuildRequired struct {
	Reason                 string `json:"reason"`
	IndexedChunkingVersion int    `json:"indexed_chunking_version"`
	CurrentChunkingVersion int    `json:"current_chunking_version"`
	LegacyChunking         bool   `json:"legacy_chunking,omitempty"`
	Command                string `json:"command"`
}

// statusRebuild runs the check index and index-update run before writing: a
// mismatch is a rebuild requirement, nil is none, and a failure to read the
// version is an error, since the status could not say whether one is needed.
func statusRebuild(ctx context.Context, storage semantic.Storage) (*rebuildRequired, error) {
	err := semantic.CheckChunkingVersion(ctx, storage, semantic.CurrentChunkingVersion)
	var mismatch *semantic.ChunkingVersionError
	switch {
	case err == nil:
		return nil, nil
	case errors.As(err, &mismatch):
		return &rebuildRequired{
			Reason:                 semantic.StalenessReasonChunkerChanged,
			IndexedChunkingVersion: mismatch.Recorded,
			CurrentChunkingVersion: mismatch.Current,
			LegacyChunking:         mismatch.Legacy,
			Command:                rebuildCommand,
		}, nil
	}
	return nil, err
}

// statusFallbacks reads the files the index recorded as chunked as text windows,
// with why, and their paths sorted. ok is false when the backend keeps no such
// record.
func statusFallbacks(ctx context.Context, storage semantic.Storage) (fellBack map[string]semantic.FallbackReason, files []string, ok bool, err error) {
	fs, ok := storage.(semantic.FallbackStore)
	if !ok {
		return nil, nil, false, nil
	}
	fellBack, err = fs.ListFallbackFiles(ctx)
	if err != nil {
		return nil, nil, true, fmt.Errorf("failed to read the files that fell back: %w", err)
	}
	for path := range fellBack {
		files = append(files, path)
	}
	sort.Strings(files)
	return fellBack, files, true, nil
}

// indexStatusAXI is the --axi form of the status: the same fields plus help.
// --json keeps indexStatusJSON.
type indexStatusAXI struct {
	indexStatusJSON
	Help []string `json:"help,omitempty"`
}

// homeStatus is the bare run's status: the index-status payload led by the
// executable path and description, as the not_indexed home view is.
type homeStatus struct {
	Bin         string `json:"bin"`
	Description string `json:"description"`
	indexStatusAXI
}

// withStatusHelp adds next steps to the --axi status. An index with no files
// or chunks is not a working one, so it is pointed at indexing, not search.
func withStatusHelp(s indexStatusJSON) any {
	if !GlobalAXIOutput {
		return s
	}
	out := indexStatusAXI{indexStatusJSON: s}
	if s.RebuildRequired != nil {
		// index-update would be refused, so it is not offered.
		out.Help = []string{rebuildHelp}
	} else if s.FilesIndexed == 0 || s.ChunksTotal == 0 {
		out.Help = []string{"The index is empty. Run `llm-semantic index <path>` to populate it"}
	} else {
		out.Help = []string{
			"Run `llm-semantic search \"<query>\"` to search the index",
			"Run `llm-semantic index-update` to pick up changed files",
		}
	}
	return out
}

func indexStatusCmd() *cobra.Command {
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "index-status",
		Short: "Show semantic index status",
		Long:  `Display statistics about the current semantic index.`,
		Example: `  llm-semantic index-status
  llm-semantic index-status --index-dir .index/docs
  llm-semantic index-status --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIndexStatus(cmd.Context(), jsonOutput)
		},
	}

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")

	return cmd
}

func runIndexStatus(ctx context.Context, jsonOutput bool) error {
	return runStatus(ctx, jsonOutput, false)
}

// runStatus reports the index status; home adds the bare run's bin and
// description to the structured payload.
func runStatus(ctx context.Context, jsonOutput, home bool) error {
	indexPath := findIndexPath()
	if indexPath == "" && storageType != "qdrant" {
		// An error, not a printed notice: exiting 0 here told a script that
		// the status check succeeded when there was no index to check.
		return withHelp(semantic.ErrIndexNotFound(), indexMissingHelp...)
	}

	// For Qdrant, we need to probe the embedder to get dimensions
	embeddingDim := 0
	embedderOffline := false
	if storageType == "qdrant" {
		embedder, err := createEmbedder()
		if err != nil {
			slog.Debug("embedder unavailable, trying offline mode", "error", err)
			embedderOffline = true
		} else {
			testEmbed, err := embedder.Embed(ctx, "test")
			if err != nil {
				slog.Debug("embedder probe failed, trying offline mode", "error", err)
				embedderOffline = true
			} else {
				embeddingDim = len(testEmbed)
			}
		}

		// For offline Qdrant status, we can't create the storage without dimensions
		// Report limited info instead
		if embedderOffline {
			collection := resolveCollectionName()
			if jsonOutput || GlobalAXIOutput {
				offline := map[string]interface{}{
					"indexed":          "unknown",
					"storage":          "qdrant",
					"collection":       collection,
					"embedder_offline": true,
					"message":          "Embedder service unavailable. Cannot retrieve full index status.",
				}
				if home {
					offline["bin"] = executableDisplayPath()
					offline["description"] = rootDescription
				}
				// indent=false: compact here too, for the same reason.
				return emitJSON(os.Stdout, offline, false)
			}
			fmt.Printf("Semantic Index Status (Limited - Embedder Offline)\n")
			fmt.Printf("==================================================\n")
			fmt.Printf("Storage:       qdrant\n")
			fmt.Printf("Collection:    %s\n", collection)
			fmt.Printf("\nEmbedder service is offline. Cannot retrieve full index status.\n")
			fmt.Printf("Start the embedder service to see complete statistics.\n")
			return nil
		}
	}

	// Open storage
	storage, err := createStorage(indexPath, embeddingDim)
	if err != nil {
		return fmt.Errorf("failed to open index: %w", err)
	}
	// Status only reads; close has no pending writes to flush.
	defer func() { _ = storage.Close() }()

	// Get stats
	stats, err := storage.Stats(ctx)
	if err != nil {
		return fmt.Errorf("failed to get stats: %w", err)
	}

	// Get calibration metadata (optional - may not exist)
	calibration, calErr := storage.GetCalibrationMetadata(ctx)
	if calErr != nil {
		slog.Debug("calibration metadata not available", "error", calErr)
	}

	fellBack, fallbackFiles, fallbackKept, err := statusFallbacks(ctx, storage)
	if err != nil {
		return err
	}

	rebuild, err := statusRebuild(ctx, storage)
	if err != nil {
		return err
	}

	if jsonOutput || GlobalAXIOutput {
		result := indexStatusJSON{
			Indexed:      true,
			Storage:      storageType,
			FilesIndexed: stats.FilesIndexed,
			ChunksTotal:  stats.ChunksTotal,
			LastUpdated:  stats.LastUpdated,
			Calibration:  calibration,

			RebuildRequired: rebuild,
		}
		if fallbackKept {
			n := len(fallbackFiles)
			result.FilesFallback = &n
			result.FallbackFiles = fallbackFiles
			for _, path := range fallbackFiles {
				switch fellBack[path] {
				case semantic.FallbackParseBudget:
					result.FallbackParseBudgetFiles = append(result.FallbackParseBudgetFiles, path)
				case semantic.FallbackChunkerFailed:
					result.FallbackChunkerFailedFiles = append(result.FallbackChunkerFailedFiles, path)
				}
			}
		}
		if storageType == "qdrant" {
			result.Collection = resolveCollectionName()
		} else {
			result.Path = indexPath
		}
		if home {
			// Under --json Help stays nil, so the status fields are
			// indexStatusJSON's.
			out := homeStatus{Bin: executableDisplayPath(), Description: rootDescription}
			out.indexStatusAXI = indexStatusAXI{indexStatusJSON: result}
			if h, ok := withStatusHelp(result).(indexStatusAXI); ok {
				out.indexStatusAXI = h
			}
			return emitStdout(out)
		}
		return emitStdout(withStatusHelp(result))
	}

	fmt.Printf("Semantic Index Status\n")
	fmt.Printf("=====================\n")
	if storageType == "qdrant" {
		fmt.Printf("Storage:       qdrant\n")
		fmt.Printf("Collection:    %s\n", resolveCollectionName())
	} else {
		fmt.Printf("Index path:    %s\n", indexPath)
	}
	fmt.Printf("Files indexed: %d\n", stats.FilesIndexed)
	fmt.Printf("Total chunks:  %d\n", stats.ChunksTotal)
	fmt.Printf("Last updated:  %s\n", stats.LastUpdated)
	if rebuild != nil {
		fmt.Printf("Rebuild required: %s. Run `%s` to rebuild it; index-update is refused until then.\n",
			chunkerChangedText(semantic.Staleness{
				IndexedChunkingVersion: rebuild.IndexedChunkingVersion,
				CurrentChunkingVersion: rebuild.CurrentChunkingVersion,
				LegacyChunking:         rebuild.LegacyChunking,
			}, ""), rebuildCommand)
	}
	if fallbackKept {
		fmt.Printf("Text windows:  %d files\n", len(fallbackFiles))
		for _, path := range fallbackFiles {
			why := "parse failed"
			switch fellBack[path] {
			case semantic.FallbackParseBudget:
				why = "parse budget"
			case semantic.FallbackChunkerFailed:
				why = "chunker failed"
			}
			fmt.Printf("  %s (%s)\n", path, why)
		}
	}

	// Display calibration info
	fmt.Printf("\nCalibration\n")
	fmt.Printf("-----------\n")
	if calibration != nil {
		fmt.Printf("Model:         %s\n", calibration.EmbeddingModel)
		fmt.Printf("Calibrated:    %s\n", calibration.CalibrationDate.Format("2006-01-02 15:04:05"))
		fmt.Printf("Perfect match: %.4f\n", calibration.PerfectMatchScore)
		fmt.Printf("Baseline:      %.4f\n", calibration.BaselineScore)
		fmt.Printf("Score range:   %.4f\n", calibration.ScoreRange)
		fmt.Printf("Thresholds:    high=%.4f, medium=%.4f, low=%.4f\n",
			calibration.HighThreshold, calibration.MediumThreshold, calibration.LowThreshold)
	} else {
		fmt.Printf("Status:        Not performed\n")
		fmt.Printf("Run 'llm-semantic index' to calibrate\n")
	}

	return nil
}
