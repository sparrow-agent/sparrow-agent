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
