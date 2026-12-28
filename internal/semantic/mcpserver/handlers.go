package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic/config"
)

// BinaryPath is the path to the llm-semantic binary
// Defaults to "llm-semantic" (PATH lookup), falls back to /usr/local/bin
var BinaryPath = "llm-semantic"

// CommandTimeout is the default timeout for command execution
// Increased to 120s for index/update operations which can be slow
// Can be overridden via LLM_SEMANTIC_TIMEOUT env var (in seconds)
var CommandTimeout = 120 * time.Second

// cancelWaitDelay bounds how long ExecuteHandler keeps waiting for the output
// pipe to close after CommandTimeout has killed the command.
const cancelWaitDelay = time.Second

// argBuilder is a function that builds CLI arguments from the args map
type argBuilder struct {
	build    func(args map[string]interface{}) []string
	validate func(args map[string]interface{}) error // optional validation, nil means no extra validation
	profile  string                                  // auto-injected profile (e.g., "memory", "code"); empty = no injection
	// positional names the tool argument the builder passes as CLI
	// positionals, after a "--". A value starting with "-" is refused.
	positional string
}

// commandRegistry maps command names to their argument builders.
// This provides compile-time verification that all commands are handled
// and makes it easy to see which commands exist.
var commandRegistry = map[string]argBuilder{
	"search":            {build: buildSearchArgs, validate: validateSearchArgs, positional: "query"},
	"search_code":       {build: buildSearchCodeArgs, validate: validateSearchArgs, profile: "code", positional: "query"},
	"search_docs":       {build: buildSearchDocsArgs, validate: validateSearchArgs, profile: "docs", positional: "query"},
	"search_memory":     {build: buildSearchMemoryArgs, validate: validateSearchArgs, profile: "memory", positional: "query"},
	"multisearch":       {build: buildMultisearchArgs, validate: validateMultisearchArgs, positional: "queries"},
	"index":             {build: buildIndexArgs, validate: nil, positional: "path"},
	"index_status":      {build: buildStatusArgs, validate: nil},
	"index_update":      {build: buildUpdateArgs, validate: nil, positional: "path"},
	"memory_store":      {build: buildMemoryStoreArgs, validate: nil, profile: "memory"},
	"memory_search":     {build: buildMemorySearchArgs, validate: validateMemorySearchArgs, profile: "memory", positional: "query"},
	"memory_promote":    {build: buildMemoryPromoteArgs, validate: nil, profile: "memory", positional: "id"},
	"memory_list":       {build: buildMemoryListArgs, validate: nil, profile: "memory"},
	"memory_delete":     {build: buildMemoryDeleteArgs, validate: nil, profile: "memory", positional: "id"},
	"memory_stats":      {build: buildMemoryStatsArgs, validate: nil, profile: "memory"},
	"collection_delete": {build: buildCollectionDeleteArgs, validate: nil},
	"callers":           {build: buildCallersArgs, validate: validateCallersArgs, positional: "symbol"},
	"impact":            {build: buildImpactArgs, validate: validateImpactArgs, positional: "symbol"},
}

// RegisteredCommands returns a list of all registered command names.
// Useful for testing and documentation.
func RegisteredCommands() []string {
	cmds := make([]string, 0, len(commandRegistry))
	for cmd := range commandRegistry {
		cmds = append(cmds, cmd)
	}
	return cmds
}

func init() {
	if timeoutStr := os.Getenv("LLM_SEMANTIC_TIMEOUT"); timeoutStr != "" {
		if seconds, err := strconv.Atoi(timeoutStr); err == nil && seconds > 0 {
			CommandTimeout = time.Duration(seconds) * time.Second
		}
	}

	// Resolve binary to absolute path
	if resolvedPath, err := exec.LookPath(BinaryPath); err == nil {
		// Found in PATH - use the resolved absolute path
		BinaryPath = resolvedPath
	} else {
		// Not in PATH, fallback to standard install location
		if _, err := os.Stat("/usr/local/bin/llm-semantic"); err == nil {
			BinaryPath = "/usr/local/bin/llm-semantic"
		}
	}
}

// resolveProfileSettings applies profile-based defaults to args
// Profile values are used only if the corresponding arg is not already set
func resolveProfileSettings(args map[string]interface{}) error {
	profile, hasProfile := args["profile"].(string)

	// If no profile, nothing to do
	if !hasProfile || profile == "" {
		return nil
	}

	// If no config specified, use default path
	configPath, hasConfig := args["config"].(string)
	if !hasConfig || configPath == "" {
		configPath = config.DefaultConfigPath
	}

	// Unknown profiles are rejected here; GetProfileConfig would quietly fall
	// back to the code profile.
	if !config.IsValidProfile(profile) {
		return fmt.Errorf("unknown profile: %s (valid profiles: %s)", profile, strings.Join(config.ValidProfiles(), ", "))
	}

	// Load the config file through the CLI's parser - fail fast if profile is
	// set but config can't be loaded
	cfg, err := config.LoadConfig(configPath)
	if err != nil {
		return fmt.Errorf("config required for profile %q: %w (expected at %s)", profile, err, configPath)
	}

	pc := cfg.GetProfileConfig(profile)
	collection, storage := pc.Collection, pc.Storage

	// Apply profile values as defaults (only if not explicitly set)
	if _, hasCollection := args["collection"].(string); !hasCollection || args["collection"] == "" {
		if collection != "" {
			args["collection"] = collection
		}
	}

	if _, hasStorage := args["storage"].(string); !hasStorage || args["storage"] == "" {
		if storage != "" {
			args["storage"] = storage
		}
	}

	return nil
}

// ExecuteHandler executes the appropriate command for a tool
func ExecuteHandler(toolName string, args map[string]interface{}) (string, error) {
	// Strip prefix to get command name
	cmdName := stripPrefix(toolName)

	// Inject profile from registry if the command has one and user didn't explicitly set it
	if builder, ok := commandRegistry[cmdName]; ok && builder.profile != "" {
		if _, hasProfile := args["profile"].(string); !hasProfile || args["profile"] == "" {
			args["profile"] = builder.profile
		}
	}

	// Resolve profile-based settings before building args (now with profile injected)
	if err := resolveProfileSettings(args); err != nil {
		return "", fmt.Errorf("failed to resolve profile settings: %w", err)
	}

	// Build command args
	cmdArgs, err := buildArgs(cmdName, args)
	if err != nil {
		return "", err
	}

	// Add --axi so the CLI emits TOON for the model
	extra := []string{"--axi"}

	// Forward current env vars as explicit flags to ensure subprocess gets fresh values
	if apiURL := os.Getenv("LLM_SEMANTIC_API_URL"); apiURL != "" {
		extra = append(extra, "--api-url", apiURL)
	}
	if model := os.Getenv("LLM_SEMANTIC_MODEL"); model != "" {
		extra = append(extra, "--model", model)
	}

	// Pass config and profile to CLI so it can resolve storage/collection from config
	if cfgPath, ok := args["config"].(string); ok && cfgPath != "" {
		extra = append(extra, "--config", cfgPath)
	} else if _, hasProfile := args["profile"].(string); hasProfile {
		extra = append(extra, "--config", config.DefaultConfigPath)
	}
	if p, ok := args["profile"].(string); ok && p != "" {
		extra = append(extra, "--profile", p)
	}
	cmdArgs = insertFlags(cmdArgs, extra)

	// Execute command
	ctx, cancel := context.WithTimeout(context.Background(), CommandTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, BinaryPath, cmdArgs...)
	killProcessGroupOnCancel(cmd)
	// Backstop for a descendant the group kill cannot reach (one that left the
	// group, or any grandchild off Unix): once the deadline has fired, stop
	// waiting on the output pipe after this long rather than until it closes.
	cmd.WaitDelay = cancelWaitDelay
	output, err := cmd.CombinedOutput()

	// os/exec also starts WaitDelay when the child exits on its own, so a
	// child that exited 0 while a descendant held the pipe surfaces as
	// ErrWaitDelay. The command succeeded; report it that way.
	if errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil && cmd.ProcessState.Success() {
		err = nil
	}

	if ctx.Err() == context.DeadlineExceeded {
		return "", fmt.Errorf("command %q timed out after %v", cmdName, CommandTimeout)
	}

	if err != nil {
		// Include both the error and any output for better diagnostics
		if len(output) > 0 {
			return "", fmt.Errorf("command %q failed: %w\nOutput: %s", cmdName, err, string(output))
		}
		return "", fmt.Errorf("command %q failed: %w", cmdName, err)
	}

	return string(output), nil
}

// insertFlags puts flags right after the subcommand words at the head of
// cmdArgs, so they land before the "--" that precedes any positional.
// Subcommand words never start with "-", and a builder emits nothing but
// flags and the "--" after them.
func insertFlags(cmdArgs, flags []string) []string {
	i := 0
	for i < len(cmdArgs) && !strings.HasPrefix(cmdArgs[i], "-") {
		i++
	}
	out := make([]string, 0, len(cmdArgs)+len(flags))
	out = append(out, cmdArgs[:i]...)
	out = append(out, flags...)
	return append(out, cmdArgs[i:]...)
}

// withPositionals appends values as CLI positionals after a "--", so a value
// is never read as an option. It appends nothing when there are no values.
func withPositionals(cmdArgs []string, values ...string) []string {
	if len(values) == 0 {
		return cmdArgs
	}
	return append(append(cmdArgs, "--"), values...)
}

// validatePositional refuses a tool value that would reach the CLI as a
// positional and starts with "-". The "--" already keeps it from being read
// as an option; refusing it as well means a prompt-injected value such as
// {"path":"--api-url=http://host"} is reported, not quietly searched for.
func validatePositional(key string, args map[string]interface{}) error {
	var values []string
	switch v := args[key].(type) {
	case string:
		values = []string{v}
	case []interface{}, []string:
		values = getStringSlice(args, key)
	}
	for _, v := range values {
		if strings.HasPrefix(v, "-") {
			return fmt.Errorf("%s %q starts with \"-\"; a %s may not start with \"-\" (for a path, write ./%s)", key, v, key, v)
		}
	}
	return nil
}

func stripPrefix(toolName string) string {
	if len(toolName) > len(ToolPrefix) {
		return toolName[len(ToolPrefix):]
	}
	return toolName
}

// buildArgs builds CLI arguments for the given tool using the command registry
func buildArgs(cmdName string, args map[string]interface{}) ([]string, error) {
	builder, ok := commandRegistry[cmdName]
	if !ok {
		return nil, fmt.Errorf("unknown command: %s", cmdName)
	}

	if builder.positional != "" {
		if err := validatePositional(builder.positional, args); err != nil {
			return nil, err
		}
	}

	// Run validation if defined
	if builder.validate != nil {
		if err := builder.validate(args); err != nil {
			return nil, err
		}
	}

	return builder.build(args), nil
}

// validateSearchArgs validates search command arguments
func validateSearchArgs(args map[string]interface{}) error {
	query, ok := args["query"].(string)
	if !ok || strings.TrimSpace(query) == "" {
		return fmt.Errorf("search requires a non-empty query")
	}
	return nil
}

func buildCallersArgs(args map[string]interface{}) []string {
	cmdArgs := []string{"callers"}

	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}
	if depth, ok := getInt(args, "depth"); ok {
		cmdArgs = append(cmdArgs, "--depth", strconv.Itoa(depth))
	}
	if limit, ok := getInt(args, "limit"); ok {
		cmdArgs = append(cmdArgs, "--limit", strconv.Itoa(limit))
	}
	if getBool(args, "resolved_only") {
		cmdArgs = append(cmdArgs, "--resolved-only")
	}
	if symbol, ok := args["symbol"].(string); ok && symbol != "" {
		cmdArgs = withPositionals(cmdArgs, symbol)
	}

	return cmdArgs
}

// validateCallersArgs validates callers command arguments
func validateCallersArgs(args map[string]interface{}) error {
	symbol, ok := args["symbol"].(string)
	if !ok || strings.TrimSpace(symbol) == "" {
		return fmt.Errorf("callers requires a non-empty symbol")
	}
	return validateWalkArgs("callers", args)
}

// validateWalkArgs checks the depth and limit that callers and impact share,
// so both tools refuse the same values with the same words.
func validateWalkArgs(cmdName string, args map[string]interface{}) error {
	if depth, ok := getInt(args, "depth"); ok && (depth < 1 || depth > 5) {
		return fmt.Errorf("%s depth must be between 1 and 5", cmdName)
	}
	if limit, ok := getInt(args, "limit"); ok && limit < 1 {
		return fmt.Errorf("%s limit must be a positive integer", cmdName)
	}
	return nil
}

func buildImpactArgs(args map[string]interface{}) []string {
	cmdArgs := []string{"impact"}
	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}
	if depth, ok := getInt(args, "depth"); ok {
		cmdArgs = append(cmdArgs, "--depth", strconv.Itoa(depth))
	}
	if limit, ok := getInt(args, "limit"); ok {
		cmdArgs = append(cmdArgs, "--limit", strconv.Itoa(limit))
	}
	if getBool(args, "history") {
		cmdArgs = append(cmdArgs, "--history")
	}
	if symbol, ok := args["symbol"].(string); ok && symbol != "" {
		cmdArgs = withPositionals(cmdArgs, symbol)
	}
	return cmdArgs
}

func validateImpactArgs(args map[string]interface{}) error {
	symbol, ok := args["symbol"].(string)
	if !ok || strings.TrimSpace(symbol) == "" {
		return fmt.Errorf("impact requires a non-empty symbol")
	}
	return validateWalkArgs("impact", args)
}

// validateMemorySearchArgs validates memory_search command arguments
func validateMemorySearchArgs(args map[string]interface{}) error {
	query, ok := args["query"].(string)
	if !ok || strings.TrimSpace(query) == "" {
		return fmt.Errorf("memory_search requires a non-empty query")
	}
	return nil
}

// validateMultisearchArgs validates multisearch command arguments
func validateMultisearchArgs(args map[string]interface{}) error {
	// Get raw queries (don't use getStringSlice which filters empties)
	queriesRaw, ok := args["queries"].([]interface{})
	if !ok || len(queriesRaw) == 0 {
		return fmt.Errorf("multisearch requires at least one query")
	}
	if len(queriesRaw) > 10 {
		return fmt.Errorf("multisearch supports up to 10 queries, got %d", len(queriesRaw))
	}
	// Check for empty queries
	for i, q := range queriesRaw {
		s, ok := q.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return fmt.Errorf("query at index %d cannot be empty", i)
		}
	}
	return nil
}

func buildSearchArgs(args map[string]interface{}) []string {
	cmdArgs := []string{"search"}

	// The CLI rejects --top below 1; a non-positive top_k means its default.
	if topK, ok := getInt(args, "top_k"); ok && topK > 0 {
		cmdArgs = append(cmdArgs, "--top", strconv.Itoa(topK))
	}
	if threshold, ok := getThreshold(args); ok {
		cmdArgs = append(cmdArgs, "--threshold", fmt.Sprintf("%.4f", threshold))
	}
	if typeFilter, ok := args["type"].(string); ok && typeFilter != "" {
		cmdArgs = append(cmdArgs, "--type", typeFilter)
	}
	if pathFilter, ok := args["path"].(string); ok && pathFilter != "" {
		cmdArgs = append(cmdArgs, "--path", pathFilter)
	}
	// Note: --axi is already added globally by ExecuteHandler, no need to add here
	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}

	// Hybrid search parameters
	if getBool(args, "hybrid") {
		cmdArgs = append(cmdArgs, "--hybrid")
	}
	if fusionK, ok := getInt(args, "fusion_k"); ok {
		cmdArgs = append(cmdArgs, "--fusion-k", strconv.Itoa(fusionK))
	}
	if fusionAlpha, ok := getFloat(args, "fusion_alpha"); ok {
		cmdArgs = append(cmdArgs, "--fusion-alpha", fmt.Sprintf("%.4f", fusionAlpha))
	}

	// Recency boost parameters
	if getBool(args, "recency_boost") {
		cmdArgs = append(cmdArgs, "--recency-boost")
	}
	if recencyFactor, ok := getFloat(args, "recency_factor"); ok {
		cmdArgs = append(cmdArgs, "--recency-factor", fmt.Sprintf("%.4f", recencyFactor))
	}
	if recencyDecay, ok := getInt(args, "recency_decay"); ok {
		cmdArgs = append(cmdArgs, "--recency-decay", strconv.Itoa(recencyDecay))
	}

	// Multi-profile search
	if profiles := getStringSlice(args, "profiles"); len(profiles) > 0 {
		cmdArgs = append(cmdArgs, "--profiles", strings.Join(profiles, ","))
	}

	// Reranking parameters
	if getBool(args, "rerank") {
		cmdArgs = append(cmdArgs, "--rerank")
	}
	if rerankCandidates, ok := getInt(args, "rerank_candidates"); ok && rerankCandidates > 0 {
		cmdArgs = append(cmdArgs, "--rerank-candidates", strconv.Itoa(rerankCandidates))
	}
	if rerankThreshold, ok := getFloat(args, "rerank_threshold"); ok && rerankThreshold > 0 {
		cmdArgs = append(cmdArgs, "--rerank-threshold", fmt.Sprintf("%.4f", rerankThreshold))
	}
	if getBool(args, "no_rerank") {
		cmdArgs = append(cmdArgs, "--no-rerank")
	}

	// Prefilter parameters
	if getBool(args, "prefilter") {
		cmdArgs = append(cmdArgs, "--prefilter")
	}
	if prefilterTop, ok := getInt(args, "prefilter_top"); ok && prefilterTop > 0 {
		cmdArgs = append(cmdArgs, "--prefilter-top", strconv.Itoa(prefilterTop))
	}
	if query, ok := args["query"].(string); ok && query != "" {
		cmdArgs = withPositionals(cmdArgs, query)
	}

	return cmdArgs
}

// buildSearchCodeArgs builds args for search_code (convenience wrapper with code profile)
func buildSearchCodeArgs(args map[string]interface{}) []string {
	return buildSearchArgs(args)
}

// buildSearchDocsArgs builds args for search_docs (convenience wrapper with docs profile)
func buildSearchDocsArgs(args map[string]interface{}) []string {
	return buildSearchArgs(args)
}

// buildSearchMemoryArgs builds args for search_memory (convenience wrapper with memory profile)
func buildSearchMemoryArgs(args map[string]interface{}) []string {
	return buildMemorySearchArgs(args)
}

func buildMultisearchArgs(args map[string]interface{}) []string {
	cmdArgs := []string{"multisearch"}

	// The CLI rejects --top below 1; a non-positive top_k means its default.
	if topK, ok := getInt(args, "top_k"); ok && topK > 0 {
		cmdArgs = append(cmdArgs, "--top", strconv.Itoa(topK))
	}
	if threshold, ok := getThreshold(args); ok {
		cmdArgs = append(cmdArgs, "--threshold", fmt.Sprintf("%.4f", threshold))
	}
	// Handle both "profiles" (array) and "profile" (single string) parameters
	// "profiles" takes precedence if both are specified
	if profiles := getStringSlice(args, "profiles"); len(profiles) > 0 {
		cmdArgs = append(cmdArgs, "--profiles", strings.Join(profiles, ","))
	} else if profile, ok := args["profile"].(string); ok && profile != "" {
		// Single profile specified - convert to profiles flag
		cmdArgs = append(cmdArgs, "--profiles", profile)
	}
	if getBool(args, "no_boost") {
		cmdArgs = append(cmdArgs, "--no-boost")
	}
	if getBool(args, "no_dedupe") {
		cmdArgs = append(cmdArgs, "--no-dedupe")
	}
	if output, ok := args["output"].(string); ok && output != "" {
		cmdArgs = append(cmdArgs, "--output", output)
	}
	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}

	// Queries are positionals, after the "--"
	return withPositionals(cmdArgs, getStringSlice(args, "queries")...)
}

func buildIndexArgs(args map[string]interface{}) []string {
	cmdArgs := []string{"index"}

	if includes, ok := args["include"].([]interface{}); ok {
		for _, inc := range includes {
			if s, ok := inc.(string); ok {
				cmdArgs = append(cmdArgs, "--include", s)
			}
		}
	}
	if excludes, ok := args["exclude"].([]interface{}); ok {
		for _, exc := range excludes {
			if s, ok := exc.(string); ok {
				cmdArgs = append(cmdArgs, "--exclude", s)
			}
		}
	}
	if getBool(args, "exclude_tests") {
		cmdArgs = append(cmdArgs, "--exclude-tests")
	}
	if getBool(args, "force") {
		cmdArgs = append(cmdArgs, "--force")
	}
	if batchSize, ok := getInt(args, "batch_size"); ok && batchSize > 0 {
		cmdArgs = append(cmdArgs, "--batch-size", strconv.Itoa(batchSize))
	}
	if parallel, ok := getInt(args, "parallel"); ok && parallel > 0 {
		cmdArgs = append(cmdArgs, "--parallel", strconv.Itoa(parallel))
	}
	if embedBatchSize, ok := getInt(args, "embed_batch_size"); ok && embedBatchSize > 0 {
		cmdArgs = append(cmdArgs, "--embed-batch-size", strconv.Itoa(embedBatchSize))
	}
	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}
	if profile, ok := args["profile"].(string); ok && profile != "" {
		cmdArgs = append(cmdArgs, "--profile", profile)
	}
	if getBool(args, "recalibrate") {
		cmdArgs = append(cmdArgs, "--recalibrate")
	}
	if getBool(args, "skip_calibration") {
		cmdArgs = append(cmdArgs, "--skip-calibration")
	}
	if path, ok := args["path"].(string); ok && path != "" {
		cmdArgs = withPositionals(cmdArgs, path)
	}

	return cmdArgs
}

func buildStatusArgs(args map[string]interface{}) []string {
	cmdArgs := []string{"index-status"}

	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}

	return cmdArgs
}

func buildUpdateArgs(args map[string]interface{}) []string {
	cmdArgs := []string{"index-update"}

	if includes, ok := args["include"].([]interface{}); ok {
		for _, inc := range includes {
			if s, ok := inc.(string); ok {
				cmdArgs = append(cmdArgs, "--include", s)
			}
		}
	}
	if excludes, ok := args["exclude"].([]interface{}); ok {
		for _, exc := range excludes {
			if s, ok := exc.(string); ok {
				cmdArgs = append(cmdArgs, "--exclude", s)
			}
		}
	}
	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}
	if profile, ok := args["profile"].(string); ok && profile != "" {
		cmdArgs = append(cmdArgs, "--profile", profile)
	}
	if path, ok := args["path"].(string); ok && path != "" {
		cmdArgs = withPositionals(cmdArgs, path)
	}

	return cmdArgs
}

// Helper functions

func getBool(args map[string]interface{}, key string) bool {
	if v, ok := args[key].(bool); ok {
		return v
	}
	return false
}

func getInt(args map[string]interface{}, key string) (int, bool) {
	switch v := args[key].(type) {
	case int:
		return v, true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case float32:
		return int(v), true
	case string:
		if i, err := strconv.Atoi(v); err == nil {
			return i, true
		}
	}
	return 0, false
}

func getFloat(args map[string]interface{}, key string) (float64, bool) {
	switch v := args[key].(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case string:
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

// getThreshold extracts and validates threshold from args (must be 0.0-1.0)
func getThreshold(args map[string]interface{}) (float64, bool) {
	if threshold, ok := getFloat(args, "threshold"); ok {
		// Clamp to valid range [0.0, 1.0]
		if threshold < 0.0 {
			threshold = 0.0
		} else if threshold > 1.0 {
			threshold = 1.0
		}
		return threshold, true
	}
	return 0, false
}

// getStringSlice extracts a string slice from args
// Handles both []interface{} (from JSON) and []string
func getStringSlice(args map[string]interface{}, key string) []string {
	switch v := args[key].(type) {
	case []interface{}:
		result := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				result = append(result, s)
			}
		}
		return result
	case []string:
		return v
	}
	return nil
}

// Memory command builders

func buildMemoryStoreArgs(args map[string]interface{}) []string {
	cmdArgs := []string{"memory", "store"}

	if question, ok := args["question"].(string); ok && question != "" {
		cmdArgs = append(cmdArgs, "--question", question)
	}
	if answer, ok := args["answer"].(string); ok && answer != "" {
		cmdArgs = append(cmdArgs, "--answer", answer)
	}
	if tags, ok := args["tags"].(string); ok && tags != "" {
		cmdArgs = append(cmdArgs, "--tags", tags)
	}
	if source, ok := args["source"].(string); ok && source != "" {
		cmdArgs = append(cmdArgs, "--source", source)
	}
	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}
	if filePath, ok := args["file_path"].(string); ok && filePath != "" {
		cmdArgs = append(cmdArgs, "--file-path", filePath)
	}
	if sprints, ok := args["sprints"].(string); ok && sprints != "" {
		cmdArgs = append(cmdArgs, "--sprints", sprints)
	}
	if files, ok := args["files"].(string); ok && files != "" {
		cmdArgs = append(cmdArgs, "--files", files)
	}

	return cmdArgs
}

func buildMemorySearchArgs(args map[string]interface{}) []string {
	cmdArgs := []string{"memory", "search"}

	// The CLI rejects --top below 1; a non-positive top_k means its default.
	if topK, ok := getInt(args, "top_k"); ok && topK > 0 {
		cmdArgs = append(cmdArgs, "--top", strconv.Itoa(topK))
	}
	if threshold, ok := getThreshold(args); ok {
		cmdArgs = append(cmdArgs, "--threshold", fmt.Sprintf("%.4f", threshold))
	}
	if tags, ok := args["tags"].(string); ok && tags != "" {
		cmdArgs = append(cmdArgs, "--tags", tags)
	}
	if status, ok := args["status"].(string); ok && status != "" {
		cmdArgs = append(cmdArgs, "--status", status)
	}
	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}
	if getBool(args, "decay") {
		cmdArgs = append(cmdArgs, "--decay")
	}
	if decayHalfLife, ok := getFloat(args, "decay_half_life"); ok && decayHalfLife > 0 {
		cmdArgs = append(cmdArgs, "--decay-half-life", fmt.Sprintf("%.1f", decayHalfLife))
	}
	if getBool(args, "hybrid") {
		cmdArgs = append(cmdArgs, "--hybrid")
	}
	if query, ok := args["query"].(string); ok && query != "" {
		cmdArgs = withPositionals(cmdArgs, query)
	}

	return cmdArgs
}

func buildMemoryPromoteArgs(args map[string]interface{}) []string {
	// Profile injected by ExecuteHandler from registry
	cmdArgs := []string{"memory", "promote"}

	if target, ok := args["target"].(string); ok && target != "" {
		cmdArgs = append(cmdArgs, "--target", target)
	}
	if section, ok := args["section"].(string); ok && section != "" {
		cmdArgs = append(cmdArgs, "--section", section)
	}
	if getBool(args, "force") {
		cmdArgs = append(cmdArgs, "--force")
	}
	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}
	if id, ok := args["id"].(string); ok && id != "" {
		cmdArgs = withPositionals(cmdArgs, id)
	}

	return cmdArgs
}

func buildMemoryListArgs(args map[string]interface{}) []string {
	// Profile injected by ExecuteHandler from registry
	cmdArgs := []string{"memory", "list"}

	if limit, ok := getInt(args, "limit"); ok {
		cmdArgs = append(cmdArgs, "--limit", strconv.Itoa(limit))
	}
	if status, ok := args["status"].(string); ok && status != "" {
		cmdArgs = append(cmdArgs, "--status", status)
	}
	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}

	return cmdArgs
}

func buildMemoryDeleteArgs(args map[string]interface{}) []string {
	// Profile injected by ExecuteHandler from registry
	cmdArgs := []string{"memory", "delete"}

	if getBool(args, "force") {
		cmdArgs = append(cmdArgs, "--force")
	}
	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}
	if id, ok := args["id"].(string); ok && id != "" {
		cmdArgs = withPositionals(cmdArgs, id)
	}

	return cmdArgs
}

func buildCollectionDeleteArgs(args map[string]interface{}) []string {
	cmdArgs := []string{"collection", "delete"}

	// Use domain if no explicit profile is set
	profile, hasProfile := args["profile"].(string)
	if !hasProfile || profile == "" {
		if domain, ok := args["domain"].(string); ok && domain != "" {
			profile, hasProfile = domain, true
		}
	}

	if hasProfile && profile != "" {
		cmdArgs = append(cmdArgs, "--profile", profile)
	}
	if getBool(args, "force") {
		cmdArgs = append(cmdArgs, "--force")
	}
	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}

	return cmdArgs
}

func buildMemoryStatsArgs(args map[string]interface{}) []string {
	// Profile injected by ExecuteHandler from registry
	cmdArgs := []string{"memory", "stats"}

	if id, ok := args["id"].(string); ok && id != "" {
		cmdArgs = append(cmdArgs, "--id", id)
	}
	if minRetrievals, ok := getInt(args, "min_retrievals"); ok {
		cmdArgs = append(cmdArgs, "--min-retrievals", strconv.Itoa(minRetrievals))
	}
	if status, ok := args["status"].(string); ok && status != "" {
		cmdArgs = append(cmdArgs, "--status", status)
	}
	if tags, ok := args["tags"].(string); ok && tags != "" {
		cmdArgs = append(cmdArgs, "--tags", tags)
	}
	if limit, ok := getInt(args, "limit"); ok && limit > 0 {
		cmdArgs = append(cmdArgs, "--limit", strconv.Itoa(limit))
	}
	if getBool(args, "history") {
		cmdArgs = append(cmdArgs, "--history")
	}
	if getBool(args, "prune") {
		cmdArgs = append(cmdArgs, "--prune")
	}
	if olderThan, ok := getInt(args, "older_than"); ok {
		cmdArgs = append(cmdArgs, "--older-than", strconv.Itoa(olderThan))
	}
	if getBool(args, "yes") {
		cmdArgs = append(cmdArgs, "--yes")
	}
	if storage, ok := args["storage"].(string); ok && storage != "" {
		cmdArgs = append(cmdArgs, "--storage", storage)
	}
	if collection, ok := args["collection"].(string); ok && collection != "" {
		cmdArgs = append(cmdArgs, "--collection", collection)
	}

	return cmdArgs
}
