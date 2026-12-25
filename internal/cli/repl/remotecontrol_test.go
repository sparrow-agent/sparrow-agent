package repl

import (
	"bufio"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
)

func TestRemoteTurnAfterDisconnect(t *testing.T) {
	cwd := t.TempDir()
	mgr, err := trust.NewManager(filepath.Join(cwd, "trust.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, store := range []*trust.Manager{nil, mgr} {
		// The browser disconnected after submitting. A local answer belongs
		// to the next local prompt, never to the pending remote turn.
		deps := replDeps{remote: &remoteSession{}, cwd: cwd, trust: store, in: bufio.NewReader(strings.NewReader("yes\n"))}
		check := beforeToolCall(deps, io.Discard, true)
		for _, name := range []string{"bash", "write", "edit", "task"} {
			if d := check(t.Context(), agentcore.AgentToolCall{Name: name}); d == nil || !d.Block {
				t.Errorf("store available=%v: %s was not blocked", store != nil, name)
			}
		}
		if d := check(t.Context(), agentcore.AgentToolCall{Name: "read"}); d != nil {
			t.Error("read was gated")
		}
		if line, err := deps.in.ReadString('\n'); err != nil || line != "yes\n" {
			t.Error("consumed local input")
		}
	}
}

func TestLocalTurnWhileWaitingForBrowser(t *testing.T) {
	cwd := t.TempDir()
	mgr, err := trust.NewManager(filepath.Join(cwd, "trust.json"))
	if err != nil {
		t.Fatal(err)
	}
	deps := replDeps{remote: &remoteSession{}, cwd: cwd, trust: mgr, in: bufio.NewReader(strings.NewReader("yes\nno\n"))}
	check := beforeToolCall(deps, io.Discard, false)
	call := agentcore.AgentToolCall{Name: "bash"}
	if d := check(t.Context(), call); d != nil {
		t.Fatal("local approval ignored")
	}
	if d := check(t.Context(), call); d == nil || !d.Block {
		t.Fatal("local rejection ignored")
	}
}
