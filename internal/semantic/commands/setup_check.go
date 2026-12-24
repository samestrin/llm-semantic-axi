package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/samestrin/llm-semantic-axi/v2/pkg/output"
	"github.com/spf13/cobra"
)

// setupCheckTimeout bounds the whole embedder check, so a server that accepts
// and never answers cannot hang setup. A variable so tests can shorten it.
var setupCheckTimeout = 5 * time.Second

// ollamaDefaultURL is where a stock Ollama listens. It is only ever suggested:
// the check asks the URL index and search would use.
const ollamaDefaultURL = "http://localhost:11434"

// setupCheckResult is what --check-embedder prints. Pull and Env are the lines
// that fix a failed check.
type setupCheckResult struct {
	failurePayload
	Embedder string   `json:"embedder"`
	Status   string   `json:"status"` // ready, model_missing or unavailable
	URL      string   `json:"url"`
	Model    string   `json:"model"`
	Pull     string   `json:"pull,omitempty"`
	Env      []string `json:"env,omitempty"`
}

// newSetupCheckResult fills in the endpoint, the model and the lines that would
// fix them. urlSet is false when apiURL is only the built-in default, which is
// not where Ollama listens.
func newSetupCheckResult(apiURL string, urlSet bool, model string) setupCheckResult {
	if model == "" {
		model = defaultOpenAIModel
	}
	envURL := ollamaDefaultURL
	if urlSet && usableHTTPURL(apiURL) {
		// llm-semantic appends /v1/embeddings itself.
		envURL = strings.TrimSuffix(strings.TrimRight(semantic.RedactURL(apiURL), "/"), "/v1")
	}
	return setupCheckResult{
		Embedder: "ollama",
		URL:      semantic.RedactURL(apiURL),
		Model:    model,
		Pull:     "ollama pull " + shellQuote(model),
		Env: []string{
			"export LLM_SEMANTIC_API_URL=" + shellQuote(envURL),
			"export LLM_SEMANTIC_MODEL=" + shellQuote(model),
		},
	}
}

// usableHTTPURL is false for a URL such as localhost:11434, which has no scheme
// and which no request can be sent to.
func usableHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// hasURLSecrets reports whether RedactURL drops part of raw that may be needed
// to reach the server.
func hasURLSecrets(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.User != nil || u.RawQuery != "")
}

// runSetupCheck reports whether the configured Ollama can serve the configured
// model. It only asks: it never pulls a model, writes a file or registers an
// agent.
func runSetupCheck(cmd *cobra.Command, w io.Writer, embedder string) error {
	if embedder != "ollama" {
		// Worded as cobra words a bad flag value, so it exits 2.
		return withHelp(fmt.Errorf("invalid argument %q for \"--check-embedder\" flag: use 'ollama'", embedder), helpPointer(cmd))
	}
	if embedderType != "openai" && embedderType != "" {
		return usageError(cmd, fmt.Sprintf("--check-embedder ollama cannot be combined with --embedder %s, which calls its hosted API and never Ollama", embedderType))
	}

	// An empty --api-url means the built-in default, as it does to the embedder.
	target, urlSet := apiURL, cmd.Flag("api-url").Changed || os.Getenv("LLM_SEMANTIC_API_URL") != ""
	if target == "" {
		target, urlSet = "http://localhost:8080", false
	}
	res := newSetupCheckResult(target, urlSet, model)

	ctx, cancel := context.WithTimeout(cmd.Context(), setupCheckTimeout)
	defer cancel()
	present, err := semantic.OllamaHasModel(ctx, semantic.EmbedderConfig{APIURL: target, Model: res.Model, APIKey: openAIKey()})

	next := "Run the `pull` line and the `env` lines, then repeat this command"
	switch {
	case err != nil:
		res.Status = "unavailable"
		next = "Start Ollama, run the `pull` line and the `env` lines, then repeat this command"
		if !urlSet {
			err = fmt.Errorf("%w; no embedding API URL is set, so this is llm-semantic's default, not Ollama's", err)
		}
	case !present:
		res.Status = "model_missing"
		err = fmt.Errorf("the Ollama at %s does not have the model %s", res.URL, res.Model)
	default:
		res.Status = "ready"
		res.Pull, res.Env = "", nil
		if GlobalAXIOutput {
			res.Help = []string{
				"Run `llm-semantic index .` with the same URL and model to build the index",
				"Run `llm-semantic setup` to register the coding agents; this check registered nothing",
			}
		}
	}
	if err != nil {
		if hasURLSecrets(target) {
			err = fmt.Errorf("%w; the env line leaves out the URL's credentials and query, so add them back", err)
		}
		res.failurePayload = newFailurePayload(withHelp(err, next))
	}

	if GlobalJSONOutput || GlobalAXIOutput {
		return reportResult(res, err)
	}
	if err == nil {
		_, werr := fmt.Fprintf(w, "ready: Ollama at %s has the model %s\n", res.URL, res.Model)
		return werr
	}
	if _, werr := fmt.Fprintf(w, "Error: %v\n\nStart Ollama if it is not running, then run:\n  %s\n", err, strings.Join(append([]string{res.Pull}, res.Env...), "\n  ")); werr != nil {
		return errors.Join(err, werr)
	}
	return &output.ReportedError{Err: err}
}
