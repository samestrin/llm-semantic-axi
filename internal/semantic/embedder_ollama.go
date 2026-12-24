package semantic

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// maxOllamaTagsBytes caps the model list read from a server that may not be
// Ollama at all.
const maxOllamaTagsBytes = 8 << 20

// OllamaHasModel reports whether the Ollama server at cfg.APIURL holds
// cfg.Model. It sends one GET /api/tags, so it never pulls or loads a model.
// An error means the server gave no usable answer, not that the model is
// missing. ctx bounds the whole request.
func OllamaHasModel(ctx context.Context, cfg EmbedderConfig) (bool, error) {
	shown := RedactURL(cfg.APIURL)
	url, err := joinURL(cfg.APIURL, "/api/tags")
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, fmt.Errorf("cannot reach Ollama at %s (%s)", shown, rootCause(err))
	}
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("cannot reach Ollama at %s (%s)", shown, rootCause(err))
	}
	defer func() { _ = resp.Body.Close() }() // Read-only; read errors are returned.
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("%s did not answer as Ollama: GET /api/tags returned status %d", shown, resp.StatusCode)
	}

	var tags struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxOllamaTagsBytes)).Decode(&tags); err != nil {
		return false, fmt.Errorf("%s did not answer as Ollama: GET /api/tags returned no readable model list (%s)", shown, rootCause(err))
	}
	// LM Studio answers 200 to any path, with an error body.
	if tags.Models == nil {
		return false, fmt.Errorf("%s did not answer as Ollama: GET /api/tags returned no model list", shown)
	}
	want := ollamaTagged(cfg.Model)
	for _, m := range tags.Models {
		if ollamaTagged(m.Name) == want {
			return true, nil
		}
	}
	return false, nil
}

// ollamaTagged spells out the :latest tag Ollama gives a name without one. A
// colon before the last slash is a registry port, not a tag.
func ollamaTagged(name string) string {
	if strings.Contains(name[strings.LastIndex(name, "/")+1:], ":") {
		return name
	}
	return name + ":latest"
}
