package agent_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/agent"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func TestSDKEntrypointsReturnErrorOnProviderFailure(t *testing.T) {
	hermetic(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, `{"error":{"message":"invalid api key"}}`)
	}))
	defer srv.Close()

	entrypoints := []struct {
		name string
		call func(s *agent.Session) (string, error)
	}{
		{"Prompt", func(s *agent.Session) (string, error) {
			return s.Prompt(context.Background(), "hello")
		}},
		{"Stream", func(s *agent.Session) (string, error) {
			return s.Stream(context.Background(), "hello", func(string) {})
		}},
		{"StreamEvents", func(s *agent.Session) (string, error) {
			return s.StreamEvents(context.Background(), "hello", func(agent.Event) {})
		}},
		{"StreamContent", func(s *agent.Session) (string, error) {
			return s.StreamContent(context.Background(), []agent.ContentPart{agent.TextPart("hello")}, func(agent.Event) {})
		}},
	}

	for _, ep := range entrypoints {
		t.Run(ep.name, func(t *testing.T) {
			sess, err := agent.New(
				agent.WithModel("test-model"),
				agent.WithBaseURL(srv.URL+"/v1"),
				agent.WithProtocol("openai"),
				agent.WithAPIKey("test-only"),
				agent.WithoutTools(),
			)
			if err != nil {
				t.Fatalf("agent.New: %v", err)
			}
			defer sess.Close()

			var settled *agent.AgentSettledEvent
			unsub := sess.Subscribe(func(ev agent.Event) {
				if se, ok := ev.(agent.AgentSettledEvent); ok {
					cp := se
					settled = &cp
				}
			})
			defer unsub()

			text, err := ep.call(sess)
			if err == nil {
				t.Fatalf("%s returned nil error (text=%q), want 401 error", ep.name, text)
			}
			if !strings.Contains(err.Error(), "401") {
				t.Fatalf("%s error = %q, want 401", ep.name, err.Error())
			}
			if settled == nil {
				t.Fatalf("%s did not emit AgentSettledEvent", ep.name)
			}
			if settled.Reason != "error" || settled.Error != err.Error() {
				t.Fatalf("%s settled = %+v, want reason=error error=%q", ep.name, settled, err.Error())
			}
		})
	}
}

func TestSDKEntrypointsReturnErrorOnMidStreamFailure(t *testing.T) {
	hermetic(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial \"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = fmt.Fprint(w, "data: {\"error\":{\"message\":\"upstream reset\"}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	sess, err := agent.New(
		agent.WithModel("test-model"),
		agent.WithBaseURL(srv.URL+"/v1"),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-only"),
		agent.WithoutTools(),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	defer sess.Close()

	var settled *agent.AgentSettledEvent
	unsub := sess.Subscribe(func(ev agent.Event) {
		if se, ok := ev.(agent.AgentSettledEvent); ok {
			cp := se
			settled = &cp
		}
	})
	defer unsub()

	_, err = sess.Prompt(context.Background(), "hello")
	if err == nil {
		t.Fatal("Prompt returned nil error on mid-stream failure")
	}
	if !strings.Contains(err.Error(), "upstream reset") {
		t.Fatalf("Prompt error = %q, want upstream reset", err.Error())
	}
	if settled == nil || settled.Reason != "error" || settled.Error != err.Error() {
		t.Fatalf("settled = %+v, want reason=error error=%q", settled, err.Error())
	}
}

func TestResetConcurrentAppendUsageAndGettersNoRace(t *testing.T) {
	hermetic(t)
	t.Setenv("OPENROUTER_API_KEY", "test-key")

	store := session.NewMemoryStore()
	sess, err := agent.New(
		agent.WithModel("openrouter/free"),
		agent.WithSessionStore(store),
		agent.WithoutTools(),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	defer sess.Close()

	stop := make(chan struct{})
	var errCount atomic.Int64
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if err := sess.AppendUsage(agent.UsageRecord{Source: "test", InputTokens: 1}); err != nil {
					errCount.Add(1)
				}
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = sess.Model()
				_ = sess.Provider()
				_ = sess.ThinkingLevel()
			}
		}
	}()

	for i := 0; i < 500; i++ {
		if err := sess.SetModel("openrouter/other"); err != nil {
			t.Fatalf("SetModel: %v", err)
		}
		sess.Reset()
	}
	close(stop)
	wg.Wait()
	if errCount.Load() != 0 {
		t.Fatalf("AppendUsage returned %d errors during Reset race test", errCount.Load())
	}
}
