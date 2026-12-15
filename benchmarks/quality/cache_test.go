package quality

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
)

// Defends exact-input cache replay: the same bytes return the stored real-model
// vector in a batch's requested order, while one missing input rejects the whole
// request rather than returning a partially valid response.
func TestCacheServesOpenAIRequestsAndRejectsMissingEntries(t *testing.T) {
	vectors := map[string][]float32{
		"alpha": {0.25, -0.5},
		"beta":  {0.75, 1.25},
	}
	path := t.TempDir() + "/vectors.cache"
	if err := SaveCache(path, "real-model", vectors); err != nil {
		t.Fatal(err)
	}
	cache, err := LoadCache(path)
	if err != nil {
		t.Fatal(err)
	}
	if cache.Model != "real-model" || cache.Dimensions != 2 || len(cache.vectors) != 2 {
		t.Fatalf("cache metadata = %s/%d, %d vectors", cache.Model, cache.Dimensions, len(cache.vectors))
	}
	server := httptest.NewServer(cache)
	defer server.Close()

	body := bytes.NewBufferString(`{"model":"real-model","input":["beta","alpha"]}`)
	resp, err := http.Post(server.URL+"/v1/embeddings", "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || len(got.Data) != 2 || got.Data[0].Index != 0 || got.Data[1].Index != 1 ||
		!reflect.DeepEqual(got.Data[0].Embedding, vectors["beta"]) || !reflect.DeepEqual(got.Data[1].Embedding, vectors["alpha"]) {
		t.Fatalf("response status/data = %d/%+v", resp.StatusCode, got)
	}

	resp, err = http.Post(server.URL+"/v1/embeddings", "application/json", strings.NewReader(`{"model":"real-model","input":["alpha","absent"]}`))
	if err != nil {
		t.Fatal(err)
	}
	var failure map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&failure); err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(failure["error"].(map[string]any)["message"].(string), "missing embedding") {
		t.Fatalf("missing entry response = %d %+v", resp.StatusCode, failure)
	}

	for name, request := range map[string]string{
		"wrong model": `{"model":"other","input":"alpha"}`,
		"bad input":   `{"model":"real-model","input":[1]}`,
		"empty input": `{"model":"real-model","input":[]}`,
		"bad JSON":    `{`,
	} {
		resp, err = http.Post(server.URL+"/v1/embeddings", "application/json", strings.NewReader(request))
		if err != nil {
			t.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, resp.StatusCode)
		}
	}
	resp, err = http.Get(server.URL + "/v1/embeddings")
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET: status %d, want 404", resp.StatusCode)
	}
}

// Defends cache validation against a header or truncated payload describing
// vectors that are not actually present.
func TestCacheRejectsInvalidShape(t *testing.T) {
	if err := SaveCache(t.TempDir()+"/bad.cache", "model", map[string][]float32{"a": {1, 2}, "b": {3}}); err == nil {
		t.Error("accepted inconsistent dimensions")
	}
	path := t.TempDir() + "/truncated.cache"
	if err := SaveCache(path, "model", map[string][]float32{"a": {1, float32(math.Inf(1))}}); err == nil {
		t.Error("accepted a non-finite vector")
	}
	if err := SaveCache(path, "model", map[string][]float32{"a": {1, 2}}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data[:len(data)-1], 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCache(path); err == nil {
		t.Error("accepted a truncated vector")
	}
}
