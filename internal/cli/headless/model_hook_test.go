package headless

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

type promptHookMainProvider struct {
	mainCalls int
}

func (p *promptHookMainProvider) Name() string { return "fake" }
func (p *promptHookMainProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "fake", ID: "fake-model"}}
}
func (p *promptHookMainProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	var text string
	if strings.HasPrefix(req.Context.SystemPrompt, "You are evaluating a lifecycle hook") {
		text = `{"decision":"block","reason":"hook-refused"}`
	} else {
		p.mainCalls++
		text = "main agent ran"
	}
	msg := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
		StopReason: agentcore.StopReasonEndTurn,
	}
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: msg})
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.Close()
	}()
	return s, nil
}

func TestHeadlessPromptModelHookBlocksBeforeMainLoop(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	cfgToml := "[hooks]\n[[hooks.UserPromptSubmit]]\n[[hooks.UserPromptSubmit.hooks]]\ntype = \"prompt\"\nprompt = \"block everything\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfgToml), 0o600); err != nil {
		t.Fatal(err)
	}

	fp := &promptHookMainProvider{}
	tools := run.BuiltinTools(cwd, true)
	var out, errOut bytes.Buffer
	code := Run(context.Background(), RunParams{
		Env: run.Env{
			Cwd:          cwd,
			Tools:        tools,
			Provider:     fp,
			ProviderName: "fake",
		},
		Prompt: "do work",
		Model:  "fake-model",
		Mode:   runtime.PrintMode,
	}, &out, &errOut)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1; stderr=%s", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), "hook-refused") {
		t.Fatalf("stderr missing hook reason: %s", errOut.String())
	}
	if fp.mainCalls != 0 {
		t.Fatalf("main loop ran %d model calls despite prompt hook block", fp.mainCalls)
	}
}
