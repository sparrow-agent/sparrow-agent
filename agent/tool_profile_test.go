package agent_test

import (
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/agent"
	"github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func TestWithToolProfile(t *testing.T) {
	hermetic(t)

	for _, tc := range []struct {
		name    string
		profile string
		want    string
	}{
		{"coding", "coding", "read,write,edit,grep,find,bash,bash_output,kill_bash"},
		{"minimal", "minimal", "read,write,edit,bash"},
		{"four-tools alias", "four-tools", "read,write,edit,bash"},
		{"bash-only", "bash-only", "bash"},
		{"bash alias", "bash", "bash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, err := agent.New(
				agent.WithModel("openrouter/free"),
				agent.WithToolProfile(tc.profile),
			)
			if err != nil {
				t.Fatalf("New(%s): %v", tc.profile, err)
			}
			defer sess.Close()
			if got := strings.Join(sess.ToolNames(), ","); got != tc.want {
				t.Fatalf("ToolNames() = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("invalid profile errors", func(t *testing.T) {
		if _, err := agent.New(agent.WithModel("openrouter/free"), agent.WithToolProfile("nope")); err == nil {
			t.Fatal("expected error for invalid tool profile")
		}
	})

	t.Run("WithToolProfile overrides config allowed_tools and tool_profile", func(t *testing.T) {
		cfg := config.Config{
			ToolProfile:  "coding",
			AllowedTools: []string{"read"},
		}
		sess, err := agent.New(
			agent.WithModel("openrouter/free"),
			agent.WithConfig(cfg, nil),
			agent.WithToolProfile("bash-only"),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer sess.Close()
		if got := strings.Join(sess.ToolNames(), ","); got != "bash" {
			t.Fatalf("ToolNames() = %q, want bash", got)
		}
	})

	t.Run("WithTools overrides profile allowlist and WithDisallowedTools wins", func(t *testing.T) {
		sess, err := agent.New(
			agent.WithModel("openrouter/free"),
			agent.WithToolProfile("bash-only"),
			agent.WithTools("read", "bash"),
			agent.WithDisallowedTools("bash"),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer sess.Close()
		if got := strings.Join(sess.ToolNames(), ","); got != "read" {
			t.Fatalf("ToolNames() = %q, want read", got)
		}
	})

	t.Run("WithConfig ToolProfile applies on New and Resume", func(t *testing.T) {
		store := session.NewMemoryStore()
		sess, err := agent.New(
			agent.WithModel("openrouter/free"),
			agent.WithSessionStore(store),
			agent.WithConfig(config.Config{ToolProfile: "minimal"}, nil),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		id := sess.ID()
		if got := strings.Join(sess.ToolNames(), ","); got != "read,write,edit,bash" {
			sess.Close()
			t.Fatalf("New ToolNames() = %q, want read,write,edit,bash", got)
		}
		sess.Close()

		resumed, err := agent.Resume(t.Context(), store, id,
			agent.WithModel("openrouter/free"),
			agent.WithConfig(config.Config{ToolProfile: "bash-only"}, nil),
		)
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		defer resumed.Close()
		if got := strings.Join(resumed.ToolNames(), ","); got != "bash" {
			t.Fatalf("Resume ToolNames() = %q, want bash", got)
		}
	})

	t.Run("Resume WithToolProfile(full) overrides persisted subset", func(t *testing.T) {
		store := session.NewMemoryStore()
		sess, err := agent.New(
			agent.WithModel("openrouter/free"),
			agent.WithSessionStore(store),
			agent.WithToolProfile("bash-only"),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		id := sess.ID()
		sess.Close()

		resumed, err := agent.Resume(t.Context(), store, id,
			agent.WithModel("openrouter/free"),
			agent.WithToolProfile("full"),
		)
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		defer resumed.Close()
		if !contains(resumed.ToolNames(), "read") || !contains(resumed.ToolNames(), "bash") || !contains(resumed.ToolNames(), "task") {
			t.Fatalf("Resume full ToolNames() missing expected tools: %v", resumed.ToolNames())
		}
	})
}
