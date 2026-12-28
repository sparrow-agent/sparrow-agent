package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/swarm"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func TestSDKSubagentResolverDoesNotReadHostConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	hostTOML := "[swarm.models]\nhost-only = \"nonexistent:model\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(hostTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	sess, err := New(WithModel("gpt-4o"), WithProvider("openai"), WithAPIKey("test-key"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sess.Close()
	if sess.env.Resolver == nil {
		t.Fatal("session env has no LLMResolver")
	}
	sess.env.Resolver.SetStreamOverrideForTest(func(res swarm.ResolvedLLM) provider.StreamFn {
		return func(context.Context, string, provider.LlmContext, provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			return nil, nil
		}
	})
	res, rerr := sess.env.Resolver.Resolve(swarm.ModelRequest{Model: "host-only"})
	if rerr == nil && strings.Contains(res.Source, "alias:") {
		t.Fatalf("host config.toml alias leaked into hermetic SDK session: %+v", res)
	}

	sess2, err := New(
		WithModel("gpt-4o"), WithProvider("openai"), WithAPIKey("test-key"),
		WithConfig(pubconfig.Config{Swarm: pubconfig.SwarmSettings{Models: map[string]string{"from-sdk": "openai/gpt-4o"}}}, nil),
	)
	if err != nil {
		t.Fatalf("New with config: %v", err)
	}
	defer sess2.Close()
	sess2.env.Resolver.SetStreamOverrideForTest(func(res swarm.ResolvedLLM) provider.StreamFn {
		return func(context.Context, string, provider.LlmContext, provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			return nil, nil
		}
	})
	res2, rerr := sess2.env.Resolver.Resolve(swarm.ModelRequest{Model: "from-sdk"})
	if rerr != nil || !strings.Contains(res2.Source, "alias:from-sdk") {
		t.Fatalf("WithConfig swarm alias not used: %+v %v", res2, rerr)
	}
}

func TestSDKSubagentExplicitProviderSwitch(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "openai-env")
	const model = "claude-sonnet-4-5"
	s, err := New(WithWorkingDir(t.TempDir()), WithModel(model), WithProvider("anthropic"), WithAPIKey("parent"),
		WithConfig(pubconfig.Config{Models: []pubconfig.ModelEntry{{ID: "gpt-4o"}}}, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check := func(want string) {
		t.Helper()
		got, err := s.env.Resolver.Resolve(swarm.ModelRequest{Model: "gpt-4o"})
		if err != nil || got.ProviderName != want {
			t.Fatalf("child provider = %q, want %q, err = %v", got.ProviderName, want, err)
		}
	}
	check("anthropic")
	// The parent model and resolved provider stay the same. Only the source changes.
	if err := s.SetModel(model); err != nil {
		t.Fatal(err)
	}
	check("openai")
	s.Reset()
	check("anthropic")
	if err := s.SetModel(model, WithModelProvider("openrouter"), WithModelAPIKey("router")); err != nil {
		t.Fatal(err)
	}
	check("openrouter")
}

func TestResumeSubagentProviderSource(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "openai-env")
	store := session.NewMemoryStore()
	s, err := New(WithModel("claude-sonnet-4-5"), WithSessionStore(store), WithSessionID("route"), WithAPIKey("parent"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ configured, want string }{
		{"anthropic", "anthropic"}, {"", "openai"}, {"openrouter", "openai"},
	} {
		t.Run("configured-"+tc.configured, func(t *testing.T) {
			cfg := pubconfig.Config{Provider: tc.configured, Models: []pubconfig.ModelEntry{{ID: "gpt-4o"}}}
			resumed, err := Resume(t.Context(), store, "route", WithConfig(cfg, nil), WithAPIKey("parent"))
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.Close()
			got, err := resumed.env.Resolver.Resolve(swarm.ModelRequest{Model: "gpt-4o"})
			if err != nil || got.ProviderName != tc.want {
				t.Fatalf("child provider = %q, want %q, err = %v", got.ProviderName, tc.want, err)
			}
		})
	}
}
