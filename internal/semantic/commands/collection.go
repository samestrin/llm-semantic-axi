package commands

import (
	"context"
	"fmt"

	_ "github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/spf13/cobra"
)

func collectionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "collection",
		Short: "Manage semantic index collections",
		Long: `Collection commands for managing semantic index collections.
Collections allow you to organize indexed content by domain (code, docs, memory, etc.).

Commands:
  delete - Delete all chunks for a specific domain`,
	}

	cmd.AddCommand(collectionDeleteCmd())

	return cmd
}

// ===== COLLECTION DELETE COMMAND =====

func collectionDeleteCmd() *cobra.Command {
	var (
		deleteProfile string
		force         bool
		jsonOutput    bool
		minOutput     bool
	)

	cmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete all chunks for a specific profile",
		Long: `Delete all chunks for a specific profile from the semantic index.
This removes all embedded content for the given profile (e.g., "code", "docs", "memory", "sprints").

Example:
  llm-semantic collection delete --profile memory --force

Without --force the command refuses and exits 1; it never prompts.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if deleteProfile == "" {
				return fmt.Errorf("--profile is required")
			}
			// This --profile shadows the root one, so the root hook never
			// gave it the profile's index: a docs delete opened .index and
			// reported an empty domain while the chunks sat in .index/docs.
			profile = deleteProfile
			resolveProfileIndexDir(cmd)
			// The root hook also chose the code profile's storage backend.
			storageType = resolveStorageType(cmd)
			if err := validateStorageType(storageType); err != nil {
				return fmt.Errorf("config storage setting: %w", err)
			}
			return runCollectionDelete(cmd.Context(), collectionDeleteOpts{
				domain:     deleteProfile, // domain = profile internally
				force:      force,
				jsonOutput: jsonOutput,
				minOutput:  minOutput,
			})
		},
	}

	cmd.Flags().StringVar(&deleteProfile, "profile", "", "Profile to delete (code, docs, memory, sprints)")
	cmd.Flags().BoolVar(&force, "force", false, "Confirm the delete (required; the command never prompts)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&minOutput, "min", false, "Minimal output format")

	_ = cmd.MarkFlagRequired("profile") // The flag is registered immediately above.

	return cmd
}

type collectionDeleteOpts struct {
	domain     string
	force      bool
	jsonOutput bool
	minOutput  bool
}

func runCollectionDelete(ctx context.Context, opts collectionDeleteOpts) (retErr error) {
	// Never prompt (AXI principle 6). A prompt answered "n", or a closed stdin,
	// used to return nil, so a delete that never happened exited 0.
	if !opts.force {
		return withHelp(
			fmt.Errorf("refusing to delete domain '%s' without --force: the delete removes every chunk in it and is never confirmed interactively", opts.domain),
			fmt.Sprintf("Run `llm-semantic collection delete --profile %s --force` to delete it", opts.domain),
		)
	}

	// Find index path (only needed for sqlite)
	indexPath := ""
	if storageType == "" || storageType == "sqlite" {
		indexPath = findIndexPath()
		if indexPath == "" && indexDirFromProfile {
			return withHelp(
				fmt.Errorf("no index for profile '%s' at %s: nothing was deleted", opts.domain, indexDir),
				fmt.Sprintf("Run `llm-semantic index <path> --profile %s` to build it", opts.domain),
			)
		}
		if indexPath == "" {
			return withHelp(fmt.Errorf("semantic index not found. Run 'llm-semantic index' first"), indexMissingHelp...)
		}
	}

	// Create embedder for storage dimension
	embedder, err := createEmbedder()
	if err != nil {
		return fmt.Errorf("failed to create embedder: %w", err)
	}

	embeddingDim, err := probeEmbeddingDim(ctx, embedder)
	if err != nil {
		return err
	}

	// Open storage
	storage, err := createStorage(indexPath, embeddingDim)
	if err != nil {
		return fmt.Errorf("failed to open storage: %w", err)
	}
	cleanup := &mutationCleanup{storage: storage}
	defer deferMutationCleanup(cleanup, &retErr)

	// Delete by domain
	count, err := storage.DeleteByDomain(ctx, opts.domain)
	if err != nil {
		return fmt.Errorf("failed to delete domain: %w", err)
	}

	if err := cleanup.finish(); err != nil {
		return err
	}

	// Output result
	if opts.jsonOutput || opts.minOutput || GlobalAXIOutput {
		result := map[string]interface{}{
			"status":  "deleted",
			"domain":  opts.domain,
			"deleted": count,
			"count":   count,
		}
		return emitStdout(result)
	}

	if count == 0 {
		fmt.Printf("No chunks found for domain '%s'\n", opts.domain)
	} else {
		fmt.Printf("Deleted %d chunk(s) for domain '%s'\n", count, opts.domain)
	}
	return nil
}
