package tui

import (
	"context"
	"github.com/sparrow-agent/sparrow-agent/internal/hooks"
	"github.com/sparrow-agent/sparrow-agent/internal/remotecontrol"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
)

// newRemoteTestSession builds a fresh run session over a temp-dir store for the
// remote-control lifecycle tests (no resume, no tools).
func newRemoteTestSession(t *testing.T) *runSession {
	t.Helper()
	store := newTestStore(t)
	s, _, err := newRunSessionWithStore(store, Options{})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	return s
}

// TestStartStopRemote covers the start→already-running→stop lifecycle on
// runSession: startRemote binds a listener and stores the session, a second
// start reports "already running" without replacing it, and stopRemote clears
// the session so a later start can rebind.
func TestStartStopRemote(t *testing.T) {
	s := newRemoteTestSession(t)
	if s.remote != nil {
		t.Fatal("remote should be nil before start")
	}

	url, err := s.startRemote()
	if err != nil {
		t.Fatalf("startRemote: %v", err)
	}
	if url == "" {
		t.Fatal("startRemote returned empty url")
	}
	if s.remote == nil {
		t.Fatal("remote should be set after start")
	}
	first := s.remote

	// A second start is a no-op that reports the existing url and an error,
	// leaving the running session untouched.
	url2, err := s.startRemote()
	if err == nil {
		t.Error("second startRemote should report already-running error")
	}
	if url2 != url {
		t.Errorf("second startRemote url = %q, want %q", url2, url)
	}
	if s.remote != first {
		t.Error("second startRemote must not replace the running session")
	}

	s.stopRemote()
	if s.remote != nil {
		t.Error("remote should be nil after stop")
	}

	// Stop again is a no-op.
	s.stopRemote()

	// After stopping, a fresh start rebinds cleanly.
	if _, err := s.startRemote(); err != nil {
		t.Fatalf("restart after stop: %v", err)
	}
	s.stopRemote()
}

func TestLocalAndUnpairedApproval(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	var child agentcore.BeforeToolCallFunc
	for _, approve := range []bool{false, true} {
		tools := run.ApplyToolPolicy(run.BuiltinTools(t.TempDir(), false), run.NewToolPolicy([]string{"read"}, nil))
		s, _, err := newRunSessionWithStore(newTestStore(t), Options{
			Tools:            tools,
			Approve:          approve,
			SetSubagentHooks: func(before agentcore.BeforeToolCallFunc, _ agentcore.AfterToolCallFunc) { child = before },
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, remote := range []bool{false, true} {
			if remote {
				if _, err := s.startRemote(); err != nil {
					t.Fatal(err)
				}
				defer s.stopRemote()
			}
			batch := s.buildConfig().Batch
			if _, ok := batch.Registry.Get("write"); ok {
				t.Fatal("approval expanded allowlist")
			}
			parent := batch.BeforeToolCall
			for _, gate := range []agentcore.BeforeToolCallFunc{parent, child} {
				if gate == nil {
					t.Fatal("missing approval gate")
				}
				for _, name := range []string{"read", "grep", "write", "edit", "task", "bash", "kill_bash", "schedule_create", "schedule_delete"} {
					d := gate(t.Context(), agentcore.AgentToolCall{Name: name})
					want := !approve && name != "read" && name != "grep"
					if (d != nil && d.Block) != want {
						t.Errorf("approve=%v remote=%v tool=%s decision=%v", approve, remote, name, d)
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if d := gate(ctx, agentcore.AgentToolCall{Name: "bash"}); d == nil || !d.Block {
					t.Error("cancelled call allowed")
				}
			}
		}
	}
}

// TestRemoteInputIgnoredWhileRunning routes a remoteInputMsg into an idle vs a
// running Model: while a run is in flight the prompt is not started (a busy note
// is shown instead), and the listener is always re-issued so later submissions
// keep arriving.
func TestRemoteInputIgnoredWhileRunning(t *testing.T) {
	s := newRemoteTestSession(t)
	if _, err := s.startRemote(); err != nil {
		t.Fatalf("startRemote: %v", err)
	}
	defer s.stopRemote()

	m := NewModel(Options{})
	m.session = s
	m.running = true

	updated, _ := m.Update(remoteInputMsg{text: "do something"})
	got := updated.(Model)
	if !hasSystemBlockContaining(got.transcript, "a run is in progress") {
		t.Errorf("expected a busy note in the transcript while running, blocks=%v",
			blockTexts(got.transcript))
	}
	// A run in progress must not consume the remote prompt as a new turn.
	if !got.running {
		t.Error("model should still be running; the remote prompt must not start a turn")
	}
}

// hasSystemBlockContaining reports whether any transcript block's text contains
// sub (case-insensitive substring over the rendered block texts).
func hasSystemBlockContaining(t transcript, sub string) bool {
	for _, s := range blockTexts(t) {
		if strings.Contains(strings.ToLower(s), strings.ToLower(sub)) {
			return true
		}
	}
	return false
}

type confirmSink struct {
	b        *remotecontrol.Bridge
	approve  bool
	requests int
}

func (f *confirmSink) HasClient() bool               { return true }
func (f *confirmSink) SendOutput(string)             {}
func (f *confirmSink) DismissConfirm(string)         {}
func (f *confirmSink) ConfirmTimeout() time.Duration { return time.Second }
func (f *confirmSink) SendConfirm(_ context.Context, id, _, _ string) <-chan struct{} {
	f.requests++
	f.b.OnDecide(id, f.approve, true)
	return make(chan struct{})
}

func TestRemoteGateChainsAndSharesTrust(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	t.Setenv("SPARROW_HOME", t.TempDir())
	s := newRemoteTestSession(t)
	sink := &confirmSink{}
	sink.b = remotecontrol.NewBridge(sink)
	defer sink.b.Close()
	s.remote = &remoteSession{bridge: sink.b}
	s.dispatcher = hooks.NewDispatcher(hooks.HookSet{"PreToolUse": {{Matcher: "*", Hooks: []hooks.HookConfig{{Command: "exit 2"}}}}}, s.cwd, nil)
	call := agentcore.AgentToolCall{Name: "bash"}
	check := func() {
		t.Helper()
		if d := s.buildConfig().Batch.BeforeToolCall(t.Context(), call); d == nil || !d.Block {
			t.Fatal("authorization lost")
		}
	}
	check()
	if s.trust.IsTrusted(s.cwd) {
		t.Fatal("denial granted trust")
	}
	sink.approve = true
	check()
	check()
	if sink.requests != 2 || !s.trust.IsTrusted(s.cwd) {
		t.Fatal("Always did not survive turn")
	}
}

func TestRemoteSlashPreservesDraftAndRespectsPicker(t *testing.T) {
	m := NewModel(Options{})
	m.session = newRemoteTestSession(t)
	m.input.SetValue("local draft")
	m.picker.active = true
	updated, _ := m.Update(remoteInputMsg{text: "/remote-control status"})
	m = updated.(Model)
	if len(m.transcript.blocks) != 0 || m.input.Value() != "local draft" {
		t.Fatal("picker bypassed")
	}
	m.picker.active = false
	updated, _ = m.Update(remoteInputMsg{text: "/remote-control status"})
	m = updated.(Model)
	if len(m.transcript.blocks) == 0 || m.input.Value() != "local draft" {
		t.Fatal("lost composer")
	}
}

func TestSteerFromComposerAndBrowser(t *testing.T) {
	s := newRemoteTestSession(t)
	s.steering = &cli.Steering{}
	cfg := s.buildConfig()
	s.steering.Install(&cfg)
	m := NewModel(Options{})
	m.running = true
	m.session = s
	m.input.SetValue("ordinary")
	next, _ := m.enqueueFromComposer()
	m = next.(Model)
	m.input.SetValue("/steer local")
	next, _ = m.enqueueFromComposer()
	m = next.(Model)
	next, _ = m.Update(remoteInputMsg{text: "/steer remote"})
	m = next.(Model)
	if len(m.queued) != 1 || !hasSystemBlockContaining(m.transcript, "steering pending: 2") {
		t.Fatal(m.queued)
	}
	if batch := cfg.GetSteeringMessages(t.Context()); len(batch) != 2 {
		t.Fatal(batch)
	}
	next, _ = m.Update(remoteInputMsg{text: "/steer later"})
	m = next.(Model)
	next, _ = m.Update(remoteInputMsg{text: "/steer clear"})
	if batch := cfg.GetFollowUpMessages(t.Context(), s.agentCtx); len(batch) != 0 {
		t.Fatal(batch)
	}
}
