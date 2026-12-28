package headless

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

type swarmSlashProvider struct {
	mu       sync.Mutex
	calls    int
	lastMsgs agentcore.MessageList
	sawSwarm bool
}

func (p *swarmSlashProvider) Name() string { return "fake" }
func (p *swarmSlashProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "fake", ID: "fake-model"}}
}
func (p *swarmSlashProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	p.calls++
	p.lastMsgs = append(agentcore.MessageList(nil), req.Context.Messages...)
	for _, tl := range req.Context.Tools {
		if tl.Name() == "swarm" {
			p.sawSwarm = true
		}
	}
	p.mu.Unlock()
	msg := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		Content:    agentcore.ContentList{agentcore.NewTextContent("coordinator summary done")},
		StopReason: agentcore.StopReasonEndTurn,
	}
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.SetResult(msg)
		s.Close()
	}()
	return s, nil
}

func runHeadlessSwarmCmd(t *testing.T, prompt, outputMode string, deny []string) (int, string, string, *swarmSlashProvider) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home+"/xdg")
	repo := t.TempDir()
	if err := os.WriteFile(repo+"/README.md", []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := defaultHeadlessSwarmConfig()
	env, err := run.SetupEnvWithDisabledPluginsAndConfig("fake-model", "", "", "openai", "k", false, true, "", nil, false, run.NewToolPolicy(nil, deny), repo, nil, &cfg)
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	fp := &swarmSlashProvider{}
	env.Provider = fp
	env.ProviderName = "fake"
	mode, err := ParseOutputMode(outputMode)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := Run(context.Background(), RunParams{
		Mode:          mode,
		Env:           env,
		Prompt:        prompt,
		Model:         "fake-model",
		ThinkingLevel: "off",
	}, &out, &errOut)
	return code, out.String(), errOut.String(), fp
}

func TestHeadlessSwarmStatusTextAndStreamJSON(t *testing.T) {
	code, out, errOut, fp := runHeadlessSwarmCmd(t, "/swarm status", "text", nil)
	if code != 0 || fp.calls != 0 || !strings.Contains(out, "no workers yet") {
		t.Fatalf("status: code=%d calls=%d out=%q err=%q", code, fp.calls, out, errOut)
	}
	code, out, _, _ = runHeadlessSwarmCmd(t, "/swarm models", "stream-json", nil)
	if code != 0 {
		t.Fatalf("models stream-json code=%d out=%s", code, out)
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line != "" && !json.Valid([]byte(line)) {
			t.Fatalf("stream-json stdout contains invalid JSON line: %q", line)
		}
	}
}

func TestHeadlessSwarmDisallowedAndInvalidFlagExit2(t *testing.T) {
	code, out, errOut, fp := runHeadlessSwarmCmd(t, "/swarm models", "text", []string{"swarm"})
	if code != 2 || out != "" || !strings.Contains(errOut, "unavailable") || fp.calls != 0 {
		t.Fatalf("disallowed swarm: code=%d out=%q err=%q calls=%d", code, out, errOut, fp.calls)
	}
	code, _, errOut, _ = runHeadlessSwarmCmd(t, "/swarm --bogus", "text", nil)
	if code != 2 || !strings.Contains(errOut, "unknown /swarm flag") {
		t.Fatalf("bogus flag: code=%d err=%q", code, errOut)
	}
}

func TestHeadlessSwarmLaunchBuildsCoordinatorTurn(t *testing.T) {
	code, out, errOut, fp := runHeadlessSwarmCmd(t, "/swarm -n 2 refactor auth", "text", nil)
	if code != 0 {
		t.Fatalf("launch exit=%d err=%s", code, errOut)
	}
	if fp.calls != 1 || !fp.sawSwarm {
		t.Fatalf("expected 1 coordinator model call with swarm tool available, calls=%d sawSwarm=%v", fp.calls, fp.sawSwarm)
	}
	joined := ""
	for _, m := range fp.lastMsgs {
		if um, ok := m.(agentcore.UserMessage); ok {
			joined += agentcore.ContentToText(um.Content) + "\n"
		}
	}
	if !strings.Contains(joined, "swarm coordinator") || !strings.Contains(joined, "refactor auth") {
		t.Fatalf("expected coordinator prompt with goal sent to model, got %q", joined)
	}
	if !strings.Contains(out, "coordinator summary done") {
		t.Fatalf("expected coordinator reply in stdout, got %q", out)
	}
}
