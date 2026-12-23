package config

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDiscoverModels_OpenAICompatible(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{{"id": "gpt-b"}, {"id": "gpt-a"}, {"id": "gpt-a"}},
		})
	}))
	defer srv.Close()

	models, err := DiscoverModels(context.Background(), DiscoverRequest{
		Provider: "openai",
		BaseURL:  srv.URL + "/v1",
		Protocol: "openai",
		APIKey:   "sk-test-123",
	}, nil)
	if err != nil {
		t.Fatalf("DiscoverModels: %v", err)
	}
	if gotAuth != "Bearer sk-test-123" {
		t.Errorf("Authorization = %q, want Bearer sk-test-123", gotAuth)
	}
	if len(models) != 2 || models[0].ID != "gpt-a" || models[1].ID != "gpt-b" {
		t.Fatalf("models = %+v, want [gpt-a gpt-b]", models)
	}
}

func TestDiscoverModels_Anthropic(t *testing.T) {
	var gotKey, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("x-api-key")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{{"id": "claude-sonnet-5-5"}},
		})
	}))
	defer srv.Close()

	models, err := DiscoverModels(context.Background(), DiscoverRequest{
		Provider: "anthropic",
		BaseURL:  srv.URL,
		Protocol: "anthropic",
		APIKey:   "sk-ant-xyz",
	}, nil)
	if err != nil {
		t.Fatalf("DiscoverModels: %v", err)
	}
	if gotPath != "/v1/models" {
		t.Errorf("path = %q, want /v1/models", gotPath)
	}
	if gotKey != "sk-ant-xyz" {
		t.Errorf("x-api-key = %q, want sk-ant-xyz", gotKey)
	}
	if len(models) != 1 || models[0].ID != "claude-sonnet-5-5" {
		t.Fatalf("models = %+v", models)
	}
}

func TestDiscoverModels_LlamaCppNoAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{{"id": "llama-3.3.gguf"}},
		})
	}))
	defer srv.Close()

	models, err := DiscoverModels(context.Background(), DiscoverRequest{
		Provider: "llama.cpp",
		BaseURL:  srv.URL,
	}, nil)
	if err != nil {
		t.Fatalf("DiscoverModels llama.cpp: %v", err)
	}
	if gotAuth != "" {
		t.Errorf("expected no Authorization header, got %q", gotAuth)
	}
	if len(models) != 1 || models[0].Badge != "local" || models[0].ID != "llama-3.3.gguf" {
		t.Fatalf("models = %+v", models)
	}
}

func TestDiscoverModels_OllamaFallback404AndMissingData(t *testing.T) {
	cases := []struct {
		name      string
		v1Handler http.HandlerFunc
	}{
		{
			name: "404 fallback",
			v1Handler: func(w http.ResponseWriter, r *http.Request) {
				http.NotFound(w, r)
			},
		},
		{
			name: "missing data array fallback",
			v1Handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"object":"list"}`))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					tc.v1Handler(w, r)
				case "/api/tags":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"models": []map[string]string{{"name": "qwen3:8b"}, {"name": "llama3.3:latest"}},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			models, err := DiscoverModels(context.Background(), DiscoverRequest{
				Provider: "ollama",
				BaseURL:  srv.URL,
			}, nil)
			if err != nil {
				t.Fatalf("DiscoverModels ollama: %v", err)
			}
			if len(models) != 2 || models[0].ID != "llama3.3:latest" || models[1].ID != "qwen3:8b" {
				t.Fatalf("models = %+v", models)
			}
			if models[0].Badge != "local" || models[1].Badge != "local" {
				t.Fatalf("expected badge=local, got %+v", models)
			}
		})
	}
}

func TestDiscoverModels_ErrorRedactsSecret(t *testing.T) {
	secret := "sk-ultra-secret-do-not-leak"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()

	_, err := DiscoverModels(context.Background(), DiscoverRequest{
		Provider: "openai",
		BaseURL:  srv.URL + "/v1",
		APIKey:   secret,
	}, nil)
	if err == nil {
		t.Fatal("expected error for 401")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "Bearer") {
		t.Fatalf("secret leaked in error: %v", err)
	}
}
