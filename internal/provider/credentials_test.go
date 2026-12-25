package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestProviderRedirects(t *testing.T) {
	var reached atomic.Int32
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
	}))
	defer dst.Close()
	redirect := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dst.URL, http.StatusTemporaryRedirect)
	})
	src := httptest.NewServer(redirect)
	defer src.Close()
	secure := httptest.NewTLSServer(redirect)
	defer secure.Close()
	ctx := t.Context()
	if _, err := FetchRemoteModels(ctx, src.URL, "anthropic", "test-key"); err == nil {
		t.Error("model discovery followed redirect")
	}
	for _, server := range []*httptest.Server{src, secure} {
		client := server.Client()
		_, err := StreamRequest(ctx, TransportConfig{Client: client, Decoder: &jsonDecoder{}, NewRequest: func(ctx context.Context) (*http.Request, error) {
			r, err := http.NewRequestWithContext(ctx, "GET", server.URL, nil)
			if err != nil {
				return nil, err
			}
			r.Header.Set("Authorization", "Bearer example")
			r.Header.Set("X-Api-Key", "test-key")
			return r, nil
		}})
		if err == nil {
			t.Error("stream followed redirect")
		}
		if client.CheckRedirect != nil {
			t.Error("modified caller's redirect policy")
		}
	}
	d := NewOpenAIResponsesProvider("local", src.URL, nil)
	stream, err := d.StreamCompletion(ctx, CompletionRequest{Model: "example", Config: StreamConfig{APIKey: "test-key"}})
	if err != nil {
		t.Fatal(err)
	}
	for range stream.Events() {
	}
	if reached.Load() != 0 {
		t.Fatalf("redirect destination received %d requests", reached.Load())
	}
}

func TestProviderSameOrigin(t *testing.T) {
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/list" {
			http.Redirect(w, r, "/list", http.StatusFound)
			return
		}
		if r.Header.Get("X-Api-Key") != "test-key" {
			t.Error("lost auth on same-origin redirect")
		}
		w.Write([]byte(`{"data":[{"id":"ok"}]}`))
	}))
	defer src.Close()
	if ids, err := FetchRemoteModels(t.Context(), src.URL, "anthropic", "test-key"); err != nil || len(ids) != 1 {
		t.Fatal(ids, err)
	}
}

func TestResponsesExplicitCredentialsOnly(t *testing.T) {
	for _, name := range []string{"OPENAI_PROJECT_ID", "OPENAI_ORG_ID", "OPENAI_API_KEY", "OPENAI_WEBHOOK_SECRET"} {
		t.Setenv(name, "ambient")
	}
	t.Setenv("OPENAI_BASE_URL", "https://ambient.invalid")
	for _, key := range []string{"", "explicit"} {
		d := newResponsesTestDriver("https://local.invalid/v1", func(r *http.Request) (*http.Response, error) {
			want := ""
			if key != "" {
				want = "Bearer " + key
			}
			if r.URL.Host != "local.invalid" || r.Header.Get("Authorization") != want || r.Header.Get("OpenAI-Organization") != "" || r.Header.Get("OpenAI-Project") != "" {
				t.Error("unexpected credentials or endpoint")
			}
			return sseResponse(completedFrame("ok", "id", "example", 1, 1)), nil
		})
		d.requiresAuth = false
		stream, err := d.StreamCompletion(t.Context(), CompletionRequest{Model: "example", Config: StreamConfig{APIKey: key}})
		if err != nil {
			t.Fatal(err)
		}
		drain(t, stream)
	}
}

func TestProviderRejectsSchemeChangeOnSameHost(t *testing.T) {
	first, _ := http.NewRequest("GET", "https://example.org/v1", nil)
	next, _ := http.NewRequest("GET", "http://example.org/v1", nil)
	if providerClient(nil).CheckRedirect(next, []*http.Request{first}) == nil {
		t.Fatal("allowed downgrade")
	}
}
