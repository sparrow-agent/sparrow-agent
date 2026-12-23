package config

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

const (
	defaultOllamaDiscoverBase   = "http://localhost:11434/v1"
	defaultLlamaCppDiscoverBase = "http://localhost:8080/v1"
	discoverTimeout             = 10 * time.Second
)

// DiscoverRequest describes an online or local endpoint to query for available
// models.
type DiscoverRequest struct {
	Provider   string
	BaseURL    string
	Protocol   string
	APIKey     string
	Credential string
}

// DiscoverModels queries OpenRouter, OpenAI-compatible, Anthropic, llama.cpp,
// or Ollama endpoints for their available models. Error messages never contain
// Authorization / x-api-key header values or plaintext API keys.
func DiscoverModels(ctx context.Context, req DiscoverRequest, creds *CredentialManager) ([]ModelEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	provName := strings.TrimSpace(req.Provider)
	provLower := strings.ToLower(provName)
	baseURL := strings.TrimSpace(req.BaseURL)
	protocol := strings.TrimSpace(req.Protocol)
	local := isLocalProvider(provLower)

	if provLower != "" {
		switch provLower {
		case "ollama":
			if baseURL == "" {
				baseURL = defaultOllamaDiscoverBase
			}
			if protocol == "" {
				protocol = provider.ProtocolOpenAI
			}
		case "llama.cpp", "llamacpp":
			if baseURL == "" {
				baseURL = defaultLlamaCppDiscoverBase
			}
			if protocol == "" {
				protocol = provider.ProtocolOpenAI
			}
		default:
			if spec, ok := provider.LookupProviderSpec(provName); ok {
				if baseURL == "" {
					baseURL = spec.DefaultBaseURL
				}
				if protocol == "" {
					protocol = spec.Protocol
				}
			}
		}
	}

	if baseURL == "" {
		return nil, fmt.Errorf("model discovery: no base URL configured for provider %q", provName)
	}

	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" && strings.TrimSpace(req.Credential) != "" && creds != nil {
		resolved, _, err := creds.Resolve(ctx, req.Credential)
		if err != nil {
			return nil, sanitizeError(fmt.Errorf("model discovery: resolve credential %q: %w", req.Credential, err), "")
		}
		apiKey = strings.TrimSpace(resolved)
	}
	if apiKey == "" && provName != "" && !local {
		apiKey = lookupProviderEnvKey(provName, os.Getenv)
	}

	// Ensure local llama.cpp / ollama endpoints include /v1 for the OpenAI
	// compatible /v1/models request when caller supplied a bare host URL.
	var (
		ids []string
		err error
	)
	switch provLower {
	case "ollama":
		ids, err = discoverOllamaModels(ctx, baseURL, apiKey)
	case "llama.cpp", "llamacpp":
		v1Base := ensureV1Suffix(baseURL)
		ids, err = provider.FetchRemoteModels(ctx, v1Base, provider.ProtocolOpenAI, apiKey)
	default:
		ids, err = provider.FetchRemoteModels(ctx, baseURL, protocol, apiKey)
	}
	if err != nil {
		return nil, sanitizeError(err, apiKey)
	}

	out := make([]ModelEntry, len(ids))
	for i, id := range ids {
		entry := ModelEntry{
			ID:       id,
			Provider: provName,
		}
		if strings.TrimSpace(req.BaseURL) != "" {
			entry.BaseURL = strings.TrimSpace(req.BaseURL)
		}
		if strings.TrimSpace(req.Protocol) != "" {
			entry.Protocol = strings.TrimSpace(req.Protocol)
		}
		if local {
			entry.Badge = "local"
		}
		out[i] = entry
	}
	return out, nil
}

func ensureV1Suffix(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(trimmed, "/v1") {
		return trimmed
	}
	return trimmed + "/v1"
}

func stripV1Suffix(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return strings.TrimSuffix(trimmed, "/v1")
}

// discoverOllamaModels tries GET {base}/v1/models first and falls back to
// GET {root}/api/tags when the server returns 404 or omits the JSON "data"
// array.
func discoverOllamaModels(ctx context.Context, baseURL, apiKey string) ([]string, error) {
	v1Base := ensureV1Suffix(baseURL)
	rootBase := stripV1Suffix(v1Base)

	ids, fallback, err := tryOpenAIModelsWithDataCheck(ctx, v1Base+"/models", apiKey)
	if err == nil && !fallback {
		return ids, nil
	}
	if err != nil && !fallback {
		return nil, err
	}
	return fetchOllamaTags(ctx, rootBase+"/api/tags", apiKey)
}

func tryOpenAIModelsWithDataCheck(ctx context.Context, endpoint, apiKey string) (ids []string, fallback bool, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, discoverTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, err
	}
	httpReq.Header.Set("Accept", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := (&http.Client{Timeout: discoverTimeout}).Do(httpReq)
	if err != nil {
		return nil, false, fmt.Errorf("model discovery request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, true, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, false, fmt.Errorf("model discovery read failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("model discovery: GET /v1/models returned %d", resp.StatusCode)
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, true, nil
	}
	if payload.Data == nil {
		return nil, true, nil
	}
	seen := make(map[string]struct{}, len(payload.Data))
	out := make([]string, 0, len(payload.Data))
	for _, m := range payload.Data {
		if m.ID == "" {
			continue
		}
		if _, dup := seen[m.ID]; dup {
			continue
		}
		seen[m.ID] = struct{}{}
		out = append(out, m.ID)
	}
	sort.Strings(out)
	return out, false, nil
}

func fetchOllamaTags(ctx context.Context, endpoint, apiKey string) ([]string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, discoverTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Accept", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := (&http.Client{Timeout: discoverTimeout}).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("model discovery request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("model discovery read failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("model discovery: GET /api/tags returned %d", resp.StatusCode)
	}
	var payload struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("model discovery: unexpected /api/tags response shape: %w", err)
	}
	seen := make(map[string]struct{}, len(payload.Models))
	out := make([]string, 0, len(payload.Models))
	for _, m := range payload.Models {
		if m.Name == "" {
			continue
		}
		if _, dup := seen[m.Name]; dup {
			continue
		}
		seen[m.Name] = struct{}{}
		out = append(out, m.Name)
	}
	sort.Strings(out)
	return out, nil
}

func sanitizeError(err error, secret string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if secret != "" {
		msg = strings.ReplaceAll(msg, secret, "[REDACTED]")
	}
	return fmt.Errorf("%s", msg)
}
