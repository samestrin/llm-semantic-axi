package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samestrin/llm-semantic-axi/v2/pkg/output"
)

// fakeOllama answers GET /api/tags with a model list and records every request,
// so a test can prove the check never asked the server to pull anything.
type fakeOllama struct {
	*httptest.Server

	mu       sync.Mutex
	requests []string
	auth     string
}

func newFakeOllama(t *testing.T, tagsBody string) *fakeOllama {
	t.Helper()
	fo := &fakeOllama{}
	fo.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fo.mu.Lock()
		fo.requests = append(fo.requests, r.Method+" "+r.URL.Path)
		fo.auth = r.Header.Get("Authorization")
		fo.mu.Unlock()
		if r.URL.Path != "/api/tags" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, tagsBody)
	}))
	t.Cleanup(fo.Close)
	return fo
}

func (fo *fakeOllama) seen() ([]string, string) {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	return slices.Clone(fo.requests), fo.auth
}

// tagsWith is an /api/tags answer listing names, as Ollama 0.x prints it.
func tagsWith(names ...string) string {
	models := []map[string]string{}
	for _, n := range names {
		models = append(models, map[string]string{"name": n, "model": n})
	}
	b, _ := json.Marshal(map[string]any{"models": models})
	return string(b)
}

// closedURL is the URL of a server that has stopped, so a dial is refused.
func closedURL(t *testing.T) string {
	t.Helper()
	s := httptest.NewServer(http.NotFoundHandler())
	defer s.Close()
	return s.URL
}

// runCheck runs `setup --check-embedder ollama` plus args in an empty project
// with an empty HOME, and fails if either directory gains a file.
func runCheck(t *testing.T, args ...string) (string, error) {
	t.Helper()
	homeOK := homeGuard(t)
	dir := newWorkspace(t)
	t.Setenv("OPENAI_API_KEY", "")
	out, err := runRootErr(t, append([]string{"setup", "--check-embedder", "ollama"}, args...)...)
	assertEmptyDir(t, dir)
	homeOK()
	return out, err
}

// assertReportedFailure: the command printed its own failure and exits 1.
func assertReportedFailure(t *testing.T, out string, err error) {
	t.Helper()
	var reported *output.ReportedError
	if !errors.As(err, &reported) {
		t.Fatalf("error = %v, want one already reported on stdout:\n%s", err, out)
	}
	if code := output.ExitCodeFor(err); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
}

var checkModes = map[string][]string{"toon": nil, "json": {"--json"}, "plain": {"--plain"}}

// TestSetupCheckEmbedderReady: a server holding the model exits 0 in every
// mode, with or without --dry-run, after exactly one read-only request.
func TestSetupCheckEmbedderReady(t *testing.T) {
	for mode, flags := range checkModes {
		for _, extra := range [][]string{nil, {"--dry-run"}} {
			t.Run(fmt.Sprintf("%s%v", mode, extra), func(t *testing.T) {
				fo := newFakeOllama(t, tagsWith("llama3:8b", "nomic-embed-text:latest"))

				out, err := runCheck(t, slices.Concat(flags, extra, []string{"--api-url", fo.URL})...)

				if err != nil {
					t.Fatalf("a ready server failed the check: %v\n%s", err, out)
				}
				if reqs, _ := fo.seen(); !slices.Equal(reqs, []string{"GET /api/tags"}) {
					t.Errorf("requests = %v, want only GET /api/tags", reqs)
				}
				for _, want := range []string{"ready", fo.URL, "nomic-embed-text"} {
					if !strings.Contains(out, want) {
						t.Errorf("output lacks %q:\n%s", want, out)
					}
				}
				if strings.Contains(out, "error") || strings.Contains(out, "ollama pull") {
					t.Errorf("a ready answer reads as a failure:\n%s", out)
				}
				if mode == "json" {
					decodeJSON(t, out, &map[string]any{})
				}
			})
		}
	}
}

// TestSetupCheckEmbedderFailuresPrintTheFix: with Ollama down or the model
// missing, an agent must get a structured failure, exit 1, and the exact lines
// to run, in every mode, with or without --dry-run. Nothing may be pulled for it.
func TestSetupCheckEmbedderFailuresPrintTheFix(t *testing.T) {
	for _, state := range []string{"down", "missing"} {
		for mode, flags := range checkModes {
			for _, extra := range [][]string{nil, {"--dry-run"}} {
				t.Run(fmt.Sprintf("%s/%s%v", state, mode, extra), func(t *testing.T) {
					fo := newFakeOllama(t, tagsWith("llama3:8b"))
					url, status := fo.URL, "model_missing"
					if state == "down" {
						url, status = closedURL(t), "unavailable"
					}

					out, err := runCheck(t, slices.Concat(flags, extra, []string{"--api-url", url, "--model", "mxbai-embed-large"})...)

					assertReportedFailure(t, out, err)
					pull := "ollama pull mxbai-embed-large"
					env := []string{"export LLM_SEMANTIC_API_URL=" + url, "export LLM_SEMANTIC_MODEL=mxbai-embed-large"}
					switch mode {
					case "json":
						var got setupCheckResult
						decodeJSON(t, out, &got)
						if !got.Error || got.Message == "" || got.Status != status || got.Pull != pull || !slices.Equal(got.Env, env) {
							t.Errorf("payload = %+v", got)
						}
					case "toon":
						if !strings.Contains(out, "error: true") || !strings.Contains(out, "status: "+status) {
							t.Errorf("output is not a structured failure:\n%s", out)
						}
					case "plain":
						if !strings.HasPrefix(out, "Error: ") {
							t.Errorf("plain output does not start with Error:\n%s", out)
						}
						// Each line must be copyable as it stands.
						for _, want := range append([]string{pull}, env...) {
							if !strings.Contains(out, "\n  "+want+"\n") {
								t.Errorf("no line is exactly %q:\n%s", want, out)
							}
						}
					}
					for _, want := range append([]string{pull}, env...) {
						if !strings.Contains(out, want) {
							t.Errorf("output lacks %q:\n%s", want, out)
						}
					}
					reqs, _ := fo.seen()
					for _, r := range reqs {
						if r != "GET /api/tags" {
							t.Errorf("the check sent %s", r)
						}
					}
				})
			}
		}
	}
}

// TestSetupCheckEmbedderMatchesTags: Ollama lists an untagged pull as :latest,
// and a different tag is a different model, so neither may be guessed at.
func TestSetupCheckEmbedderMatchesTags(t *testing.T) {
	for _, tc := range []struct {
		model, listed string
		ready         bool
	}{
		{"nomic-embed-text", "nomic-embed-text:latest", true},
		{"nomic-embed-text:latest", "nomic-embed-text:latest", true},
		{"nomic-embed-text:v1.5", "nomic-embed-text:v1.5", true},
		{"nomic-embed-text", "nomic-embed-text:v1.5", false},
		{"nomic-embed-text:v1.5", "nomic-embed-text:latest", false},
		{"nomic-embed", "nomic-embed-text:latest", false},
		{"host:5000/me/embed", "host:5000/me/embed:latest", true},
	} {
		t.Run(tc.model+" vs "+tc.listed, func(t *testing.T) {
			fo := newFakeOllama(t, tagsWith(tc.listed))
			out, err := runCheck(t, "--api-url", fo.URL, "--model", tc.model)
			if (err == nil) != tc.ready {
				t.Errorf("ready = %v, want %v:\n%s", err == nil, tc.ready, out)
			}
		})
	}
}

// TestSetupCheckEmbedderRejectsOtherServers: something other than Ollama may
// answer 200 to any path (LM Studio does, with an error body), and a base URL
// ending in /v1 is not one this tool can use. None of these is ready, and none
// proves a model is missing. The /v1 must not be echoed in the env line.
func TestSetupCheckEmbedderRejectsOtherServers(t *testing.T) {
	for name, body := range map[string]string{
		"no models key": `{"error":"Unexpected endpoint"}`,
		"not json":      `<html>hello</html>`,
	} {
		t.Run(name, func(t *testing.T) {
			fo := newFakeOllama(t, body)
			out, err := runCheck(t, "--api-url", fo.URL)
			assertReportedFailure(t, out, err)
			if !strings.Contains(out, "status: unavailable") {
				t.Errorf("output:\n%s", out)
			}
		})
	}
	t.Run("v1 base URL", func(t *testing.T) {
		fo := newFakeOllama(t, tagsWith("nomic-embed-text:latest"))
		out, err := runCheck(t, "--api-url", fo.URL+"/v1", "--plain")
		assertReportedFailure(t, out, err)
		if !strings.Contains(out, "status 404") || !strings.Contains(out, "  export LLM_SEMANTIC_API_URL="+fo.URL+"\n") {
			t.Errorf("output:\n%s", out)
		}
	})
}

// TestSetupCheckEmbedderIsBounded: a server that accepts and never answers must
// not hang setup.
func TestSetupCheckEmbedderIsBounded(t *testing.T) {
	old := setupCheckTimeout
	setupCheckTimeout = 50 * time.Millisecond
	t.Cleanup(func() { setupCheckTimeout = old })
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })

	start := time.Now()
	out, err := runCheck(t, "--api-url", "http://"+l.Addr().String())

	assertReportedFailure(t, out, err)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the check took %s", d)
	}
}

// TestSetupCheckEmbedderUnsetURLSuggestsOllamasPort: with no URL configured the
// tool uses localhost:8080, which is not where Ollama listens. Reporting ready
// from Ollama's own port would be a lie about what `index` will reach, and
// echoing 8080 in the env line would never fix it.
func TestSetupCheckEmbedderUnsetURLSuggestsOllamasPort(t *testing.T) {
	newWorkspace(t)
	res := newSetupCheckResult("http://localhost:8080", false, "")
	if want := []string{"export LLM_SEMANTIC_API_URL=http://localhost:11434", "export LLM_SEMANTIC_MODEL=nomic-embed-text"}; !slices.Equal(res.Env, want) {
		t.Errorf("env = %v, want %v", res.Env, want)
	}
	if res.URL != "http://localhost:8080" {
		t.Errorf("url = %q, want the one the check really used", res.URL)
	}
}

// TestSetupCheckEmbedderWithNoURLExplainsTheDefault: the first run has no URL
// set, by leaving --api-url out or by an empty value. The command must ask its
// own default, say that this is not Ollama's address, and print the lines that
// point it at Ollama, in every mode.
func TestSetupCheckEmbedderWithNoURLExplainsTheDefault(t *testing.T) {
	old := defaultAPIURL
	t.Cleanup(func() { defaultAPIURL = old })
	defaultAPIURL = closedURL(t)

	const (
		note  = "no embedding API URL is set, so this is llm-semantic's default, not Ollama's"
		pull  = "ollama pull nomic-embed-text"
		env   = "export LLM_SEMANTIC_API_URL=http://localhost:11434"
		model = "export LLM_SEMANTIC_MODEL=nomic-embed-text"
	)
	for mode, flags := range checkModes {
		for _, extra := range [][]string{nil, {"--api-url", ""}} {
			t.Run(fmt.Sprintf("%s%q", mode, extra), func(t *testing.T) {
				out, err := runCheck(t, slices.Concat(flags, extra)...)

				assertReportedFailure(t, out, err)
				for _, want := range []string{note, defaultAPIURL, pull, env, model} {
					if !strings.Contains(out, want) {
						t.Errorf("output lacks %q:\n%s", want, out)
					}
				}
				if mode != "json" {
					return
				}
				var res setupCheckResult
				decodeJSON(t, out, &res)
				if !res.Error || res.Status != "unavailable" || res.URL != defaultAPIURL || res.Pull != pull || !slices.Equal(res.Env, []string{env, model}) {
					t.Errorf("result = %+v", res)
				}
			})
		}
	}
}

// TestSetupCheckEmbedderUnusableURLIsNotEchoed: a URL with no scheme cannot be
// requested, so printing it back in the env line would never fix the check.
func TestSetupCheckEmbedderUnusableURLIsNotEchoed(t *testing.T) {
	for _, url := range []string{"localhost:11434", "127.0.0.1:11434"} {
		out, err := runCheck(t, "--api-url", url, "--plain")
		assertReportedFailure(t, out, err)
		if !strings.Contains(out, "  export LLM_SEMANTIC_API_URL=http://localhost:11434\n") {
			t.Errorf("%s: output:\n%s", url, out)
		}
	}
}

// TestSetupCheckEmbedderReadsTheEnvironment: the lines the check prints must be
// the ones that make it pass.
func TestSetupCheckEmbedderReadsTheEnvironment(t *testing.T) {
	fo := newFakeOllama(t, tagsWith("mxbai-embed-large:latest"))
	newWorkspace(t)
	t.Setenv("LLM_SEMANTIC_API_URL", fo.URL)
	t.Setenv("LLM_SEMANTIC_MODEL", "mxbai-embed-large")
	if out, err := runRootErr(t, "setup", "--check-embedder", "ollama"); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

// TestSetupCheckEmbedderKeepsSecretsOutOfTheOutput: the key is sent, as the
// embedder sends it, so a proxied Ollama does not fail the check; it and any
// URL credentials are never printed, and dropping those is said out loud.
func TestSetupCheckEmbedderKeepsSecretsOutOfTheOutput(t *testing.T) {
	for mode, flags := range checkModes {
		t.Run(mode, func(t *testing.T) {
			fo := newFakeOllama(t, tagsWith())
			url := strings.Replace(fo.URL, "http://", "http://u:hunter2@", 1) + "/?api-key=K123"
			out, err := runCheck(t, append(flags, "--api-url", url, "--api-key", "sk-secret")...)
			assertReportedFailure(t, out, err)
			for _, secret := range []string{"hunter2", "K123", "sk-secret"} {
				if strings.Contains(out, secret) {
					t.Errorf("output leaks %q:\n%s", secret, out)
				}
			}
			if !strings.Contains(out, "credentials") {
				t.Errorf("output does not say the URL's credentials were left out:\n%s", out)
			}
			if _, auth := fo.seen(); auth != "Bearer sk-secret" {
				t.Errorf("Authorization = %q", auth)
			}
		})
	}
}

// TestSetupCheckEmbedderQuotesForTheShell: the printed lines are pasted into a
// shell, so a model name must stay one word.
func TestSetupCheckEmbedderQuotesForTheShell(t *testing.T) {
	res := newSetupCheckResult("http://localhost:11434", true, "a; rm -rf b")
	if res.Pull != "ollama pull 'a; rm -rf b'" || res.Env[1] != "export LLM_SEMANTIC_MODEL='a; rm -rf b'" {
		t.Errorf("pull = %q, env = %q", res.Pull, res.Env)
	}
}

// TestSetupCheckEmbedderUsageErrors: a value or combination the check cannot
// honour must exit 2. An empty value must not fall through and register agents,
// --target would be silently ignored, and a hosted --embedder never uses Ollama.
func TestSetupCheckEmbedderUsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{"--check-embedder", "tei"},
		{"--check-embedder", ""},
		{"--check-embedder", "ollama", "--target", "claude"},
		{"--check-embedder", "ollama", "--embedder", "cohere"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			homeOK := homeGuard(t)
			dir := newWorkspace(t)
			_, err := runRootErr(t, append([]string{"setup"}, args...)...)
			if code := output.ExitCodeFor(err); code != 2 {
				t.Errorf("exit code = %d (%v), want 2", code, err)
			}
			assertEmptyDir(t, dir)
			homeOK()
		})
	}
}

// TestSetupWithoutCheckNeverCallsTheEmbedder: bare setup and its dry run keep
// registering agents and make no request.
func TestSetupWithoutCheckNeverCallsTheEmbedder(t *testing.T) {
	for _, args := range [][]string{{"setup"}, {"setup", "--dry-run"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			homeGuard(t)
			newWorkspace(t)
			fo := newFakeOllama(t, tagsWith())
			out := runRoot(t, append(args, "--api-url", fo.URL, "--plain")...)
			if n := strings.Count(out, "\n"); n != 5 || !strings.Contains(out, "settings.json") {
				t.Errorf("setup no longer lists its five files:\n%s", out)
			}
			if reqs, _ := fo.seen(); len(reqs) != 0 {
				t.Errorf("setup made requests: %v", reqs)
			}
		})
	}
}
