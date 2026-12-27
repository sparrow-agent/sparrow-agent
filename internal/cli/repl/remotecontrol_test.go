package repl

import (
	"bufio"
	"bytes"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/remotecontrol"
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

func TestRemoteInteractiveCommandsRequireLocalInput(t *testing.T) {
	p := &replProvider{reply: "hi"}
	deps, _ := newTestDeps(t, p)
	deps.goal = agenttool.NewGoalState()
	srv := remotecontrol.NewServer(remotecontrol.Config{}, nil)
	b := remotecontrol.NewBridge(srv)
	srv.SetHandler(b)
	deps.remote = &remoteSession{server: srv, bridge: b}
	for _, cmd := range []string{"/goal resume", "/goal test", "/btw test", "/exit"} {
		b.OnInput(cmd)
	}
	var out bytes.Buffer
	if err := runREPL(strings.NewReader(""), &out, deps); err != nil {
		t.Fatal(err)
	}
	if p.calls != 0 || strings.Count(out.String(), "/goal requires local terminal input") != 2 || !strings.Contains(out.String(), "/btw requires local terminal input") {
		t.Fatalf("calls=%d, output=%s", p.calls, out.String())
	}
}

func TestPlainPromptRestoresDraftOnce(t *testing.T) {
	ed := newREPLLineEditor(nil, bufio.NewReader(strings.NewReader("稿\nnext\n")), io.Discard, nil, nil)
	ed.draft = "草"
	for _, want := range []string{"草稿\n", "next\n"} {
		if got, err := ed.ReadLine("> "); err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
}

type steerNotice chan string

func (ch steerNotice) Write(p []byte) (int, error) { ch <- string(p); return len(p), nil }
func TestREPLSteerPreservesOriginAndScript(t *testing.T) {
	bridge := remotecontrol.NewBridge(nil)
	source := &promptSource{Reader: strings.NewReader("answer\n")}
	d := replDeps{source: source, in: bufio.NewReader(source), remote: &remoteSession{bridge: bridge}}
	var cfg runtime.RunConfig
	notice := make(steerNotice, 4)
	stop := d.watchRunInput(t.Context(), notice, &cfg, func() {})
	bridge.OnInput("!untrusted")
	bridge.OnInput("/steer next")
	select {
	case <-notice:
	case <-time.After(3 * time.Second):
		stop()
		t.Fatal("no steering notice")
	}
	batch := cfg.GetSteeringMessages(t.Context())
	stop()
	if len(batch) != 1 || len(d.pendingInputs) != 1 || !d.pendingInputs[0].remote || d.pendingInputs[0].text != "!untrusted" {
		t.Fatal(batch, d.pendingInputs)
	}
	if s, _ := d.in.ReadString('\n'); s != "answer\n" {
		t.Fatal("stole script input")
	}
}
