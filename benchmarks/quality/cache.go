package quality

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"sort"
)

const (
	// CacheFile is the committed corpus and query embedding cache.
	CacheFile  = "embeddings.cache"
	cacheMagic = "LSQEMB01"
)

type cacheHeader struct {
	Model      string `json:"model"`
	Dimensions int    `json:"dimensions"`
	Entries    int    `json:"entries"`
}

// Cache replays vectors keyed by the SHA-256 of their exact embedding input.
// Its binary form stores float32 values, so replay does not change the scores
// through a second rounding or inflate the committed fixture as JSON.
type Cache struct {
	Model      string
	Dimensions int
	vectors    map[[sha256.Size]byte][]float32
}

// SaveCache writes vectors produced by model. The map keys are the exact input
// strings, not their hashes; hashing here keeps producers and readers identical.
func SaveCache(path, model string, vectors map[string][]float32) error {
	cache := &Cache{Model: model, vectors: map[[sha256.Size]byte][]float32{}}
	for text, vector := range vectors {
		if cache.Dimensions == 0 {
			cache.Dimensions = len(vector)
		}
		cache.vectors[sha256.Sum256([]byte(text))] = vector
	}
	return cache.Save(path)
}

// Len is how many vectors the cache holds.
func (c *Cache) Len() int { return len(c.vectors) }

// Save writes a cache in deterministic key order.
func (c *Cache) Save(path string) error {
	if c.Model == "" || c.Dimensions < 1 || len(c.vectors) == 0 {
		return fmt.Errorf("embedding cache needs a model, positive dimensions and at least one vector")
	}
	header, err := json.Marshal(cacheHeader{Model: c.Model, Dimensions: c.Dimensions, Entries: len(c.vectors)})
	if err != nil {
		return err
	}
	keys := make([][sha256.Size]byte, 0, len(c.vectors))
	for key, vector := range c.vectors {
		if len(vector) != c.Dimensions {
			return fmt.Errorf("embedding %s has %d dimensions, want %d", hex.EncodeToString(key[:]), len(vector), c.Dimensions)
		}
		for _, value := range vector {
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				return fmt.Errorf("embedding %s contains a non-finite value", hex.EncodeToString(key[:]))
			}
		}
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return bytes.Compare(keys[i][:], keys[j][:]) < 0 })

	file, err := os.Create(path)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		_ = file.Close()
		if !ok {
			_ = os.Remove(path)
		}
	}()
	if _, err = file.Write([]byte(cacheMagic)); err != nil {
		return err
	}
	if err = binary.Write(file, binary.LittleEndian, uint32(len(header))); err != nil {
		return err
	}
	if _, err = file.Write(header); err != nil {
		return err
	}
	for _, key := range keys {
		if _, err = file.Write(key[:]); err != nil {
			return err
		}
		for _, value := range c.vectors[key] {
			if err = binary.Write(file, binary.LittleEndian, value); err != nil {
				return err
			}
		}
	}
	if err = file.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

// LoadCache reads and validates every cached vector.
func LoadCache(path string) (*Cache, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) < len(cacheMagic)+4 || string(data[:len(cacheMagic)]) != cacheMagic {
		return nil, fmt.Errorf("%s: not an llm-semantic quality embedding cache", path)
	}
	offset := len(cacheMagic)
	headerLen := int(binary.LittleEndian.Uint32(data[offset : offset+4]))
	offset += 4
	if headerLen < 1 || headerLen > 1<<20 || offset+headerLen > len(data) {
		return nil, fmt.Errorf("%s: invalid cache header length %d", path, headerLen)
	}
	var header cacheHeader
	if err := json.Unmarshal(data[offset:offset+headerLen], &header); err != nil {
		return nil, fmt.Errorf("%s: invalid cache header: %w", path, err)
	}
	offset += headerLen
	if header.Model == "" || header.Dimensions < 1 || header.Entries < 1 {
		return nil, fmt.Errorf("%s: cache needs a model, positive dimensions and entries", path)
	}
	entryLen := sha256.Size + header.Dimensions*4
	if header.Dimensions > (len(data)-offset)/4 || (len(data)-offset)/entryLen != header.Entries {
		return nil, fmt.Errorf("%s: cache payload has %d bytes, want %d entries of %d bytes", path, len(data)-offset, header.Entries, entryLen)
	}
	cache := &Cache{Model: header.Model, Dimensions: header.Dimensions, vectors: make(map[[sha256.Size]byte][]float32, header.Entries)}
	for i := 0; i < header.Entries; i++ {
		var key [sha256.Size]byte
		copy(key[:], data[offset:offset+sha256.Size])
		offset += sha256.Size
		vector := make([]float32, header.Dimensions)
		for j := range vector {
			bits := binary.LittleEndian.Uint32(data[offset : offset+4])
			offset += 4
			vector[j] = math.Float32frombits(bits)
			if math.IsNaN(float64(vector[j])) || math.IsInf(float64(vector[j]), 0) {
				return nil, fmt.Errorf("%s: embedding %s contains a non-finite value", path, hex.EncodeToString(key[:]))
			}
		}
		if _, exists := cache.vectors[key]; exists {
			return nil, fmt.Errorf("%s: duplicate embedding key %s", path, hex.EncodeToString(key[:]))
		}
		cache.vectors[key] = vector
	}
	return cache, nil
}

func (c *Cache) vector(text string) ([]float32, error) {
	key := sha256.Sum256([]byte(text))
	vector, ok := c.vectors[key]
	if !ok {
		return nil, fmt.Errorf("missing embedding for SHA-256 %s", hex.EncodeToString(key[:]))
	}
	return append([]float32(nil), vector...), nil
}

// ServeHTTP implements the OpenAI embeddings endpoint used by semantic.Embedder.
func (c *Cache) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" {
		cacheError(w, http.StatusNotFound, "endpoint not found")
		return
	}
	var request struct {
		Input json.RawMessage `json:"input"`
		Model string          `json:"model"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<20)).Decode(&request); err != nil {
		cacheError(w, http.StatusBadRequest, "invalid embeddings request: "+err.Error())
		return
	}
	if request.Model != c.Model {
		cacheError(w, http.StatusBadRequest, fmt.Sprintf("model %q does not match cache model %q", request.Model, c.Model))
		return
	}
	var inputs []string
	if err := json.Unmarshal(request.Input, &inputs); err != nil {
		var input string
		if stringErr := json.Unmarshal(request.Input, &input); stringErr != nil {
			cacheError(w, http.StatusBadRequest, "input must be a string or an array of strings")
			return
		}
		inputs = []string{input}
	}
	if len(inputs) == 0 {
		cacheError(w, http.StatusBadRequest, "input must not be empty")
		return
	}
	type item struct {
		Object    string    `json:"object"`
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	}
	items := make([]item, len(inputs))
	for i, input := range inputs {
		vector, err := c.vector(input)
		if err != nil {
			cacheError(w, http.StatusNotFound, err.Error())
			return
		}
		items[i] = item{Object: "embedding", Index: i, Embedding: vector}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": items, "model": c.Model})
}

func cacheError(w http.ResponseWriter, status int, message string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": message, "type": "invalid_request_error"}})
}

var _ http.Handler = (*Cache)(nil)
