package commands

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic/config"
	"github.com/spf13/cobra"
)

var (
	// Global flags
	apiURL         string
	model          string
	apiKey         string
	indexDir       string
	storageType    string // "sqlite" (default) or "qdrant"
	collectionName string // Qdrant collection name (default: from env or "llm_semantic")
	embedderType   string // "openai" (default), "cohere", "huggingface", "openrouter"

	// Reranker configuration
	rerankerAPIURL string // Reranker API URL (optional, enables reranking when set)
	rerankerModel  string // Reranker model name

	// Config file support
	configPath string // Path to YAML config file
	profile    string // Profile name: code (default), docs, memory, sprints

	// indexDirFromProfile is set when indexDir is the .index/<profile> default
	// rather than a path someone chose, so lookups do not fall back to the
	// code index in .index.
	indexDirFromProfile bool

	// Loaded config (cached after first load)
	loadedConfig *config.SemanticConfig

	// Global output flags accessible to all commands
	GlobalJSONOutput bool
	GlobalMinOutput  bool
)

// getDefaultAPIURL returns the API URL from environment or default
func getDefaultAPIURL() string {
	if url := os.Getenv("LLM_SEMANTIC_API_URL"); url != "" {
		return url
	}
	return defaultAPIURL
}

// getDefaultModel returns the model from environment or empty (embedder-specific default)
func getDefaultModel() string {
	if model := os.Getenv("LLM_SEMANTIC_MODEL"); model != "" {
		return model
	}
	return "" // Let embedder choose default
}

// rerankerAPIURLEnvVar is the environment variable that enables reranking.
// Every help string and error that names it builds from this constant, so the
// name a user reads is always the name getDefaultRerankerAPIURL reads.
// TestRerankerEnvNameMatchesWhatTheCodeReads pins the constant to that read.
const rerankerAPIURLEnvVar = "LLM_SEMANTIC_RERANKER_API_URL"

// getDefaultRerankerAPIURL returns the reranker API URL from environment.
// The read stays a literal: the README env-var check (sourceEnvVars) only
// sees literal os.Getenv names and rejects indirect reads.
func getDefaultRerankerAPIURL() string {
	return os.Getenv("LLM_SEMANTIC_RERANKER_API_URL")
}

// getDefaultRerankerModel returns the reranker model from environment or default
func getDefaultRerankerModel() string {
	if model := os.Getenv("LLM_SEMANTIC_RERANKER_MODEL"); model != "" {
		return model
	}
	return "Qwen/Qwen3-Reranker-0.6B"
}

// rootDescription is the one-sentence summary a bare run prints.
const rootDescription = "llm-semantic: semantic code search over a local index."

// executableDisplayPath returns the running binary's path with the home
// directory shortened to ~. It falls back to os.Args[0] if the path is unknown.
func executableDisplayPath() string {
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	home, _ := os.UserHomeDir()
	return tildePath(exe, home)
}

// tildePath replaces a leading home directory with ~.
func tildePath(path, home string) string {
	if home == "" {
		return path
	}
	if path == home {
		return "~"
	}
	if strings.HasPrefix(path, home+string(os.PathSeparator)) {
		return "~" + path[len(home):]
	}
	return path
}

// notIndexedHelp is the next step a bare run offers when no index exists.
var notIndexedHelp = []string{
	"Run `llm-semantic index .` to build the index for this directory",
	"Run `llm-semantic --help` to see every command",
}

// rootNotIndexed is the bare run's result when no index exists.
type rootNotIndexed struct {
	Bin         string   `json:"bin"`
	Description string   `json:"description"`
	Status      string   `json:"status"`
	Indexed     bool     `json:"indexed"`
	Help        []string `json:"help,omitempty"`
}

// printNotIndexed reports the not_indexed state in the selected output mode.
func printNotIndexed(jsonMode bool) error {
	out := rootNotIndexed{
		Bin:         executableDisplayPath(),
		Description: rootDescription,
		Status:      "not_indexed",
		Indexed:     false,
	}
	if GlobalAXIOutput {
		out.Help = notIndexedHelp
	}
	if jsonMode {
		return emitStdout(out)
	}
	fmt.Printf("%s\n", out.Description)
	fmt.Printf("Executable: %s\n\n", out.Bin)
	fmt.Printf("Status:  %s\n", out.Status)
	fmt.Printf("Indexed: %t\n\n", out.Indexed)
	for _, h := range notIndexedHelp {
		fmt.Printf("%s\n", h)
	}
	return nil
}

// RootCmd returns the root command for llm-semantic
func RootCmd() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "llm-semantic",
		Short: "Semantic code search with local embeddings",
		Long: `llm-semantic provides semantic code search using local embedding models.
Supports any OpenAI-compatible embedding API (TEI, Ollama, vLLM, OpenAI, Azure, etc.)`,
		SilenceErrors: true,
		SilenceUsage:  true,
		// A bare run shows content, not help: the state of the index for this
		// directory. --help and unknown subcommands are untouched.
		RunE: func(cmd *cobra.Command, args []string) error {
			jsonMode := GlobalJSONOutput || GlobalAXIOutput
			// No index is the normal state of a fresh checkout, so the home
			// view reports it as a definitive state and exits 0. It says
			// not_indexed, never ok. index-status keeps failing, because
			// scripts rely on it to check for an index; and an index that
			// exists but cannot be read still fails below.
			if storageType != "qdrant" && findIndexPath() == "" {
				return printNotIndexed(jsonMode)
			}
			if !jsonMode {
				fmt.Printf("%s\n", rootDescription)
				fmt.Printf("Executable: %s\n\n", executableDisplayPath())
			}
			return runStatus(cmd.Context(), GlobalJSONOutput, true)
		},
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			// Publish the output mode to the output package first, before
			// anything here can return an error: main() builds its error
			// formatter after Execute, and that formatter only knows the mode
			// through this default. Set unconditionally, so the value is always
			// this invocation's and never one left over from an earlier one.
			// Contradictory format flags never get this far: the argument check
			// rejectContradictoryFormats installs runs first.
			resolveOutputMode(cmd)

			// cobra checks required flags and flag groups only after this
			// hook, and with no pointer to --help. Check them here first, so a malformed
			// invocation says where to look before any config is loaded.
			if err := requiredFlagsError(cmd); err != nil {
				return err
			}
			if err := cmd.ValidateFlagGroups(); err != nil {
				return withHelp(fmt.Errorf("%w; run `%s --help` for usage", err, cmd.CommandPath()), helpPointer(cmd))
			}
			if err := checkFlagValues(cmd); err != nil {
				return err
			}
			expanded, err := expandHome(indexDir)
			if err != nil {
				return err
			}
			indexDir = expanded

			// Validate config path early (reject whitespace-only paths)
			// If user explicitly set --config but with only whitespace, report error
			if configPath != "" && strings.TrimSpace(configPath) == "" {
				return config.ErrConfigPathEmpty()
			}

			// Auto-discover config if not explicitly set
			if configPath == "" {
				if _, err := os.Stat(config.DefaultConfigPath); err == nil {
					configPath = config.DefaultConfigPath
				}
			}

			// Load config file if specified
			if configPath != "" {
				cfg, err := config.LoadConfig(configPath)
				if err != nil {
					// Error is already a SemanticError with hint, just return it
					return err
				}
				loadedConfig = cfg

				// Validate profile if specified
				if profile != "" && !config.IsValidProfile(profile) {
					return config.ErrProfileNotFound(profile, config.ValidProfiles())
				}
			}
			resolveProfileIndexDir(cmd)

			// Resolve storage type from config (if not explicitly set via flag)
			// This must happen after loading config but before any command runs
			storageType = resolveStorageType(cmd)
			if err := validateStorageType(storageType); err != nil {
				if f := cmd.Flag("storage"); f != nil && f.Changed {
					// Worded as cobra words a bad flag value, so it exits 2.
					return withHelp(fmt.Errorf("invalid argument %q for \"--storage\" flag: use 'sqlite' or 'qdrant'", storageType), helpPointer(cmd))
				}
				return fmt.Errorf("config storage setting: %w", err)
			}

			return nil
		},
	}

	// Persistent flags
	rootCmd.PersistentFlags().StringVar(&apiURL, "api-url", getDefaultAPIURL(), "Embedding API URL (OpenAI-compatible)")
	rootCmd.PersistentFlags().StringVar(&model, "model", getDefaultModel(), "Embedding model name (or set LLM_SEMANTIC_MODEL env var)")
	rootCmd.PersistentFlags().StringVar(&apiKey, "api-key", "", "API key (or set LLM_SEMANTIC_API_KEY env var)")
	rootCmd.PersistentFlags().StringVar(&indexDir, "index-dir", ".index", "Directory for semantic index")
	rootCmd.PersistentFlags().StringVar(&storageType, "storage", "sqlite", "Storage backend: sqlite (default) or qdrant")
	rootCmd.PersistentFlags().StringVar(&collectionName, "collection", "", "Qdrant collection name (default: QDRANT_COLLECTION env or 'llm_semantic')")
	rootCmd.PersistentFlags().StringVar(&embedderType, "embedder", "openai", "Embedding provider: openai (default), cohere, huggingface, openrouter")
	rootCmd.PersistentFlags().StringVar(&configPath, "config", "", "Path to YAML config file (reads 'semantic:' section)")
	rootCmd.PersistentFlags().StringVar(&profile, "profile", "", "Profile name: code (default), docs, memory, sprints")
	rootCmd.PersistentFlags().BoolVar(&GlobalJSONOutput, "json", false, "Output as JSON (compatibility mode; the default is TOON)")
	rootCmd.PersistentFlags().BoolVar(&GlobalMinOutput, "min", false, "Minimal/token-optimized TOON or JSON payload")
	rootCmd.PersistentFlags().BoolVar(&plainOutput, "plain", false, "Output as human-readable text")
	// TOON is the default, so --axi changes nothing; it stays accepted so v1
	// invocations keep working. It is bound to its own variable, not to
	// GlobalAXIOutput, which resolveOutputMode sets from all the format flags.
	rootCmd.PersistentFlags().BoolVar(&axiAlias, "axi", false, "Output as TOON (accepted for compatibility; TOON is the default)")
	GlobalAXIOutput = false
	indexDirFromProfile = false

	rootCmd.AddCommand(unwrappedCommands()...)

	// A malformed invocation names what was wrong and lists what is valid.
	// All run before any hook, so nothing reaches an embedder or the index.
	// The flag handler is inherited by every subcommand.
	rootCmd.SetFlagErrorFunc(flagError)
	rejectUnknownCommands(rootCmd)
	explainArgErrors(rootCmd)
	rejectContradictoryFormats(rootCmd)

	return rootCmd
}

// unwrappedCommands are the subcommands as declared, before RootCmd installs
// its argument checks over them.
func unwrappedCommands() []*cobra.Command {
	return []*cobra.Command{
		searchCmd(),
		searchAliasCmd("code-search", "code"),
		searchAliasCmd("docs-search", "docs"),
		searchAliasCmd("memory-search", "memory"),
		multisearchCmd(),
		indexCmd(),
		indexStatusCmd(),
		indexUpdateCmd(),
		memoryCmd(),
		collectionCmd(),
		callersCmd(),
		refsCmd(),
		impactCmd(),
		setupCmd(),
	}
}

// getAPIKey returns the API key from flag or environment
func getAPIKey() string {
	if apiKey != "" {
		return apiKey
	}
	// Environment variable fallback handled by caller
	return ""
}

// resolveCollectionName returns the Qdrant collection name using this priority:
// 1. --collection flag if specified
// 2. Profile-specific config value (e.g., code_collection)
// 3. Derived from --index-dir (e.g., ".index/code" → "code", ".index/docs" → "docs")
// 4. QDRANT_COLLECTION environment variable
// 5. Default: "llm_semantic"
func resolveCollectionName() string {
	// Priority 1: explicit --collection flag
	if collectionName != "" {
		return collectionName
	}

	// Priority 2: config value (profile-specific)
	if loadedConfig != nil {
		profileCfg := loadedConfig.GetProfileConfig(profile)
		if profileCfg.Collection != "" {
			return profileCfg.Collection
		}
	}

	// Priority 3: derive from index-dir if non-default
	if indexDir != "" && indexDir != ".index" {
		// Extract the last path component as collection name
		// e.g., ".index/code" → "code", "indexes/docs" → "docs"
		derived := deriveCollectionFromPath(indexDir)
		if derived != "" {
			return derived
		}
	}

	// Priority 4: environment variable
	if envCollection := os.Getenv("QDRANT_COLLECTION"); envCollection != "" {
		return envCollection
	}

	// Priority 5: default
	return "llm_semantic"
}

// resolveProfileIndexDir gives a non-code profile its own index directory,
// .index/<profile>, when nothing else chose one: no --index-dir (even one set
// to .index) and no config, auto-discovered or not. Sharing .index made a docs
// index skip every file the code index already held as unchanged, and a docs
// search answer with code chunks. The code profile keeps .index. Qdrant
// follows through resolveCollectionName, which derives the collection from
// the directory. A search alias calls it again after setting its profile, so
// an earlier default is taken back first.
func resolveProfileIndexDir(cmd *cobra.Command) {
	if indexDirFromProfile {
		indexDir = ".index"
		indexDirFromProfile = false
	}
	if profile == "" || profile == "code" || loadedConfig != nil {
		return
	}
	if f := cmd.Flag("index-dir"); f != nil && f.Changed {
		return
	}
	indexDir = filepath.Join(".index", profile)
	indexDirFromProfile = true
}

// resolveStorageType returns the storage type using this priority:
// 1. --storage flag if explicitly set
// 2. Profile-specific config value (e.g., code_storage)
// 3. Default: "sqlite"
func resolveStorageType(cmd *cobra.Command) string {
	// Priority 1: explicit --storage flag
	if f := cmd.Flag("storage"); f != nil && f.Changed {
		return storageType
	}

	// Priority 2: config value (profile-specific)
	if loadedConfig != nil {
		profileCfg := loadedConfig.GetProfileConfig(profile)
		if profileCfg.Storage != "" {
			return profileCfg.Storage
		}
	}

	// Priority 3: default (already set by flag default)
	return storageType
}

// resolveScope returns the include and exclude patterns to index with.
//
// An explicit flag always wins. Otherwise the profile's configured scope is
// used, so that a full rebuild and the incremental update a commit hook runs
// cover exactly the same files. When the two disagree, each commit quietly adds
// back the files the rebuild deliberately left out.
func resolveScope(cmd *cobra.Command, includes, excludes []string) ([]string, []string) {
	if loadedConfig == nil {
		return includes, excludes
	}

	pc := loadedConfig.GetProfileConfig(profile)

	// The exclude flag carries a non-empty default, so whether it was set can
	// only be answered by asking the flag, not by inspecting its value.
	if f := cmd.Flag("include"); (f == nil || !f.Changed) && len(pc.Include) > 0 {
		includes = pc.Include
	}
	if f := cmd.Flag("exclude"); (f == nil || !f.Changed) && len(pc.Exclude) > 0 {
		excludes = pc.Exclude
	}

	return includes, excludes
}

// deriveCollectionFromPath extracts a collection name from a path
// Returns the last non-empty path component, sanitized for use as a collection name
func deriveCollectionFromPath(path string) string {
	// Clean the path and get the last component
	path = strings.TrimSuffix(path, "/")
	if path == "" {
		return ""
	}

	// Get the last path component
	lastSlash := strings.LastIndex(path, "/")
	var name string
	if lastSlash >= 0 {
		name = path[lastSlash+1:]
	} else {
		name = path
	}

	// Skip if it's just ".index" or similar default
	if name == ".index" || name == "index" || name == "" {
		return ""
	}

	// Sanitize: replace invalid characters with underscores
	// Qdrant collection names should be alphanumeric with underscores
	var sanitized strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			sanitized.WriteRune(r)
		} else if r == '-' || r == '.' {
			sanitized.WriteRune('_')
		}
	}

	result := sanitized.String()
	// Ensure it doesn't start with a number
	if len(result) > 0 && result[0] >= '0' && result[0] <= '9' {
		result = "idx_" + result
	}

	return result
}

// createReranker creates a reranker if configured (via env var or flag)
// Returns nil if reranking is not configured (which is valid - reranking is optional)
func createReranker() (semantic.RerankerInterface, error) {
	// Use flag value if set, otherwise fall back to env var
	apiURL := rerankerAPIURL
	if apiURL == "" {
		apiURL = getDefaultRerankerAPIURL()
	}

	// No reranker configured - this is not an error
	if apiURL == "" {
		return nil, nil
	}

	modelName := rerankerModel
	if modelName == "" {
		modelName = getDefaultRerankerModel()
	}

	cfg := semantic.RerankerConfig{
		APIURL: apiURL,
		Model:  modelName,
	}

	return semantic.NewReranker(cfg)
}

// defaultAPIURL is the embedding API used when none is configured. A variable so
// tests can point it at a server of their own.
var defaultAPIURL = "http://localhost:8080"

// defaultOpenAIModel is the model of the default openai embedder when none is
// configured: 8K context, fast, good for code.
const defaultOpenAIModel = "nomic-embed-text"

// openAIKey is the key the default openai embedder sends, or "" for none.
func openAIKey() string {
	key := apiKey
	if key == "" {
		key = os.Getenv("LLM_SEMANTIC_API_KEY")
		if key == "" {
			key = os.Getenv("OPENAI_API_KEY")
		}
	}
	return key
}

// createEmbedder creates an embedder based on the --embedder flag
func createEmbedder() (semantic.EmbedderInterface, error) {
	switch embedderType {
	case "cohere":
		key := apiKey
		if key == "" {
			key = os.Getenv("COHERE_API_KEY")
		}
		cfg := semantic.CohereConfig{
			APIKey: key,
			Model:  model,
		}
		return semantic.NewCohereEmbedder(cfg)

	case "huggingface":
		key := apiKey
		if key == "" {
			key = os.Getenv("HUGGING_FACE_API_KEY")
			if key == "" {
				key = os.Getenv("HUGGINGFACE_API_KEY")
			}
			if key == "" {
				key = os.Getenv("HF_TOKEN")
			}
		}
		cfg := semantic.HuggingFaceConfig{
			APIKey:       key,
			Model:        model,
			WaitForModel: true,
		}
		return semantic.NewHuggingFaceEmbedder(cfg)

	case "openrouter":
		key := apiKey
		if key == "" {
			key = os.Getenv("OPENROUTER_API_KEY")
		}
		cfg := semantic.OpenRouterConfig{
			APIKey: key,
			Model:  model,
		}
		return semantic.NewOpenRouterEmbedder(cfg)

	case "openai", "":
		// Default: OpenAI-compatible (includes Ollama, vLLM, OpenAI, Azure)
		modelName := model
		if modelName == "" {
			modelName = defaultOpenAIModel
		}
		cfg := semantic.EmbedderConfig{
			APIURL: apiURL,
			Model:  modelName,
			APIKey: openAIKey(),
		}
		return semantic.NewEmbedder(cfg)

	default:
		return nil, fmt.Errorf("unknown embedder type: %s (use 'openai', 'cohere', 'huggingface', or 'openrouter')", embedderType)
	}
}

// probeEmbeddingDim returns the embedding dimension, skipping the probe for SQLite.
// SQLite stores embeddings as variable-length BLOBs and never uses the dimension value.
func probeEmbeddingDim(ctx context.Context, embedder semantic.EmbedderInterface) (int, error) {
	if storageType == "qdrant" {
		testEmbed, err := embedder.Embed(ctx, "test")
		if err != nil {
			return 0, fmt.Errorf("failed to probe embedder for dimensions: %w", err)
		}
		return len(testEmbed), nil
	}
	return 0, nil
}

// TestHelpers provides functions for tests to override global configuration.
// These should only be used in test code.

// SetStorageTypeForTesting sets the storage type and returns a cleanup function
// that restores the original value. Use with defer in tests:
//
//	cleanup := commands.SetStorageTypeForTesting("qdrant")
//	defer cleanup()
func SetStorageTypeForTesting(newType string) func() {
	old := storageType
	storageType = newType
	return func() { storageType = old }
}

// SetEmbedderTypeForTesting sets the embedder type and returns a cleanup function.
func SetEmbedderTypeForTesting(newType string) func() {
	old := embedderType
	embedderType = newType
	return func() { embedderType = old }
}

// SetAPIURLForTesting sets the API URL and returns a cleanup function.
func SetAPIURLForTesting(newURL string) func() {
	old := apiURL
	apiURL = newURL
	return func() { apiURL = old }
}

// SetCollectionNameForTesting sets the collection name and returns a cleanup function.
func SetCollectionNameForTesting(newName string) func() {
	old := collectionName
	collectionName = newName
	return func() { collectionName = old }
}

// SetConfigForTesting sets the loaded config and returns a cleanup function.
func SetConfigForTesting(cfg *config.SemanticConfig) func() {
	old := loadedConfig
	loadedConfig = cfg
	return func() { loadedConfig = old }
}

// ResetGlobalsForTesting resets all global variables to their default values.
// Useful in TestMain or test teardown.
func ResetGlobalsForTesting() {
	apiURL = getDefaultAPIURL()
	model = getDefaultModel()
	apiKey = ""
	indexDir = ".index"
	storageType = "sqlite"
	collectionName = ""
	embedderType = "openai"
	configPath = ""
	profile = ""
	indexDirFromProfile = false
	loadedConfig = nil
	GlobalJSONOutput = false
	GlobalMinOutput = false
	GlobalAXIOutput = false
	axiAlias = false
	plainOutput = false
}

// searchComponents holds initialized components needed for search operations.
// Use initSearchComponents to create and cleanup to release resources.
type searchComponents struct {
	Storage  semantic.Storage
	Embedder semantic.EmbedderInterface
}

// initSearchComponents initializes the common components needed for search operations.
// Returns components and a cleanup function. Always call cleanup when done.
//
// This consolidates the duplicated initialization code from runSearch and runMultisearch:
// - Finding index path (for sqlite)
// - Creating embedder
// - Probing embedder dimensions (for qdrant)
// - Opening storage
func initSearchComponents(ctx context.Context, createStorageFn func(indexPath string, embeddingDim int) (semantic.Storage, error)) (*searchComponents, func(), error) {
	// Find index path (only needed for sqlite)
	indexPath := ""
	if storageType == "" || storageType == "sqlite" {
		indexPath = findIndexPath()
		if indexPath == "" {
			return nil, nil, withHelp(fmt.Errorf("semantic index not found. Run 'llm-semantic index' first"), indexMissingHelp...)
		}
	}

	// Create embedder
	embedder, err := createEmbedder()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create embedder: %w", err)
	}

	// Probe embedding dimensions (skipped for SQLite)
	embeddingDim, err := probeEmbeddingDim(ctx, embedder)
	if err != nil {
		return nil, nil, err
	}

	// Open storage
	storage, err := createStorageFn(indexPath, embeddingDim)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open index: %w", err)
	}

	cleanup := func() {
		// Search only reads; close has no pending writes to flush.
		_ = storage.Close()
	}

	return &searchComponents{
		Storage:  storage,
		Embedder: embedder,
	}, cleanup, nil
}

// validateStorageType refuses a backend name nothing implements. Every command
// reads any name but "qdrant" as SQLite, so an unknown one would otherwise be
// answered from a backend the caller did not ask for.
func validateStorageType(s string) error {
	switch s {
	case "", "sqlite", "qdrant":
		return nil
	}
	return fmt.Errorf("%q is not a storage backend: use 'sqlite' or 'qdrant'", s)
}
