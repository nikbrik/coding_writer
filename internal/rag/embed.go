package rag

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float64, error)
	Model() string
	Provider() string
}

const ollamaEmbeddingMaxRunes = 1000

type FakeEmbedder struct {
	ModelID string
	Dim     int
}

func (e FakeEmbedder) Model() string {
	if e.ModelID == "" {
		return "fake/bge-m3"
	}
	return e.ModelID
}

func (e FakeEmbedder) Provider() string { return "fake" }

func (e FakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	dim := e.Dim
	if dim <= 0 {
		dim = defaultEmbeddingDim
	}
	out := make([][]float64, 0, len(texts))
	for _, text := range texts {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		vec := make([]float64, dim)
		sum := sha256.Sum256([]byte(text))
		for i := 0; i < dim; i++ {
			n := binary.BigEndian.Uint16(sum[(i*2)%len(sum) : (i*2)%len(sum)+2])
			vec[i] = float64(n%2000)/1000 - 1
		}
		out = append(out, Normalize(vec))
	}
	return out, nil
}

type OllamaEmbedder struct {
	BaseURL string
	ModelID string
	Client  *http.Client
}

type ollamaHTTPError struct {
	Endpoint   string
	StatusCode int
	Body       string
}

func (e ollamaHTTPError) Error() string {
	detail := strings.TrimSpace(e.Body)
	if detail == "" {
		return fmt.Sprintf("ollama %s status %d", e.Endpoint, e.StatusCode)
	}
	return fmt.Sprintf("ollama %s status %d: %s", e.Endpoint, e.StatusCode, detail)
}

func (e *OllamaEmbedder) Model() string {
	if e.ModelID == "" {
		return DefaultModel
	}
	return e.ModelID
}

func (e *OllamaEmbedder) Provider() string { return DefaultProvider }

func (e *OllamaEmbedder) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	base := e.BaseURL
	if base == "" {
		base = "http://127.0.0.1:11434"
	}
	client := e.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	safeTexts := truncateEmbeddingTexts(texts, ollamaEmbeddingMaxRunes)
	vectors, err := e.embedBatch(ctx, base, client, safeTexts)
	if err == nil {
		return vectors, nil
	}
	var httpErr ollamaHTTPError
	if len(safeTexts) > 0 && errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusBadRequest || httpErr.StatusCode == http.StatusNotFound) {
		legacyVectors, legacyErr := e.embedLegacy(ctx, base, client, safeTexts)
		if legacyErr == nil {
			return legacyVectors, nil
		}
		return nil, fmt.Errorf("%w; legacy /api/embeddings fallback failed: %v", err, legacyErr)
	}
	return nil, err
}

func truncateEmbeddingTexts(texts []string, maxRunes int) []string {
	if maxRunes <= 0 {
		return append([]string(nil), texts...)
	}
	out := make([]string, len(texts))
	for i, text := range texts {
		if len([]rune(text)) <= maxRunes {
			out[i] = text
			continue
		}
		var b strings.Builder
		b.Grow(maxRunes)
		count := 0
		for _, r := range text {
			if count >= maxRunes {
				break
			}
			b.WriteRune(r)
			count++
		}
		out[i] = b.String()
	}
	return out
}

func (e *OllamaEmbedder) embedBatch(ctx context.Context, base string, client *http.Client, texts []string) ([][]float64, error) {
	body := map[string]any{"model": e.Model(), "input": texts}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/embed", &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		return nil, ollamaHTTPError{Endpoint: "/api/embed", StatusCode: res.StatusCode, Body: readOllamaErrorBody(res.Body)}
	}
	var parsed struct {
		Embeddings [][]float64 `json:"embeddings"`
		Embedding  []float64   `json:"embedding"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 50*1024*1024)).Decode(&parsed); err != nil {
		return nil, err
	}
	vectors := parsed.Embeddings
	if len(vectors) == 0 && len(parsed.Embedding) > 0 {
		vectors = [][]float64{parsed.Embedding}
	}
	if len(vectors) != len(texts) {
		return nil, fmt.Errorf("ollama returned %d embeddings for %d inputs", len(vectors), len(texts))
	}
	for i := range vectors {
		vectors[i] = Normalize(vectors[i])
	}
	return vectors, nil
}

func (e *OllamaEmbedder) embedLegacy(ctx context.Context, base string, client *http.Client, texts []string) ([][]float64, error) {
	out := make([][]float64, 0, len(texts))
	for _, text := range texts {
		vec, err := e.embedLegacyOne(ctx, base, client, text)
		if err != nil {
			return nil, err
		}
		out = append(out, Normalize(vec))
	}
	return out, nil
}

func (e *OllamaEmbedder) embedLegacyOne(ctx context.Context, base string, client *http.Client, text string) ([]float64, error) {
	body := map[string]any{"model": e.Model(), "prompt": text}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/embeddings", &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		return nil, ollamaHTTPError{Endpoint: "/api/embeddings", StatusCode: res.StatusCode, Body: readOllamaErrorBody(res.Body)}
	}
	var parsed struct {
		Embedding []float64 `json:"embedding"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 50*1024*1024)).Decode(&parsed); err != nil {
		return nil, err
	}
	if len(parsed.Embedding) == 0 {
		return nil, fmt.Errorf("ollama /api/embeddings returned empty embedding")
	}
	return parsed.Embedding, nil
}

func readOllamaErrorBody(body io.Reader) string {
	data, _ := io.ReadAll(io.LimitReader(body, 4096))
	return strings.TrimSpace(string(data))
}

func Normalize(vec []float64) []float64 {
	var sum float64
	for _, v := range vec {
		sum += v * v
	}
	if sum == 0 {
		return vec
	}
	norm := math.Sqrt(sum)
	out := make([]float64, len(vec))
	for i, v := range vec {
		out[i] = v / norm
	}
	return out
}

func Cosine(a, b []float64) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var sum float64
	for i := range a {
		sum += a[i] * b[i]
	}
	return sum
}
