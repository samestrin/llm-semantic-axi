package semantic

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestOllamaHasModel: only a readable model list may say a model is present or
// missing. Every other answer is an error, because "missing" would send the
// caller to pull a model from a server that is not Ollama.
func TestOllamaHasModel(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		want    bool
		wantErr string
	}{
		{"present", 200, `{"models":[{"name":"other:1b"},{"name":"m:latest"}]}`, true, ""},
		{"missing", 200, `{"models":[{"name":"m:v2"}]}`, false, ""},
		{"no models pulled yet", 200, `{"models":[]}`, false, ""},
		{"error status", 401, `{"models":[{"name":"m:latest"}]}`, false, "status 401"},
		{"not a model list", 200, `{"error":"Unexpected endpoint"}`, false, "no model list"},
		{"not JSON", 200, `<html>`, false, "no readable model list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/tags" {
					t.Errorf("request = %s %s, want GET /api/tags", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			got, err := OllamaHasModel(context.Background(), EmbedderConfig{APIURL: srv.URL + "/", Model: "m"})

			if got != tc.want {
				t.Errorf("present = %v, want %v", got, tc.want)
			}
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// TestOllamaHasModelErrorsNeverPrintCredentials: a URL that cannot be parsed or
// reached is reported without the password or key it carries.
func TestOllamaHasModelErrorsNeverPrintCredentials(t *testing.T) {
	down := strings.Replace(closedServerURL(t), "http://", "http://u:hunter2@", 1) + "/?api-key=hunter2"
	for _, url := range []string{down, "http://u:hunter2@bad host/", "http://u:hunter2@h/%zz"} {
		_, err := OllamaHasModel(context.Background(), EmbedderConfig{APIURL: url, Model: "m"})
		if err == nil {
			t.Errorf("%s: no error", url)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("error leaks the credentials: %v", err)
		}
	}
}
