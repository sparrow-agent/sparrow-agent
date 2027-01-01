// This file wires the remote-control bridge (internal/remotecontrol, #442) into
// the interactive REPL (#443). It adds the "/remote-control" command that
// starts/stops an in-process HTTP+WebSocket server mirroring the session to a
// paired browser on the LAN, tees REPL output to that browser, merges
// browser-submitted prompts into the input loop, and routes tool-call
// confirmations to the browser while a client is connected.
//
// The design keeps the non-remote path byte-identical: when no remote session
// is active, teeWriter forwards only to stdout, the input select degenerates to
// a plain editor read (the remote channel is nil), and confirmations use the
// local stdin prompt unchanged.
package repl

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/remotecontrol"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
)

// teeWriter is an io.Writer that always forwards to a primary writer (the
// terminal) and, when a secondary is set, mirrors the same bytes to it (the
// remote browser). primaryMu serializes writes to both primary and mirror: the
// stream renderer and the agent's hook/plugin goroutines write from different
// goroutines, and a plain strings.Builder/bytes.Buffer is not safe for
// concurrent writes. Holding primaryMu across both keeps mirror order aligned
// with the terminal. mu guards only the secondary pointer, so setSecondary
// never waits on a slow mirror write.
type teeWriter struct {
	primary   io.Writer
	primaryMu sync.Mutex
	mu        sync.Mutex
	second    io.Writer
}

func newTeeWriter(primary io.Writer) *teeWriter { return &teeWriter{primary: primary} }

func (t *teeWriter) setSecondary(w io.Writer) {
	t.mu.Lock()
	t.second = w
	t.mu.Unlock()
}

func (t *teeWriter) Write(p []byte) (int, error) {
	// The primary write is authoritative for the returned count/err so terminal
	// behavior is unchanged; a mirror failure never breaks the local session.
	t.primaryMu.Lock()
	defer t.primaryMu.Unlock()
	n, err := t.primary.Write(p)
	t.mu.Lock()
	second := t.second
	t.mu.Unlock()
	if second != nil {
		_, _ = second.Write(p)
	}
	return n, err
}

// remoteSession owns the running server + bridge for one /remote-control
// activation. It is nil in deps until the command starts a session, and is
// cleared on stop.
type remoteSession struct {
	server *remotecontrol.Server
	bridge *remotecontrol.Bridge
	url    string
}

// inputChan returns the bridge's remote-input channel while a session is
// active, or nil when inactive. A nil channel blocks forever in a select, so
// the input loop transparently ignores remote input when remote control is off.
func (rs *remoteSession) inputChan() <-chan string {
	if rs == nil || rs.bridge == nil {
		return nil
	}
	return rs.bridge.RemoteInput()
}

// hasClient reports whether a browser is currently paired and connected.
func (rs *remoteSession) hasClient() bool {
	return rs != nil && rs.bridge != nil && rs.bridge.Enabled()
}

// runRemoteControl handles the "/remote-control" command and its "stop"/"status"
// subcommands. It mutates deps in place (deps.remote, deps.tee) so the input
// loop and output tee pick up the change on the next iteration.
func runRemoteControl(out io.Writer, deps *replDeps, line string) {
	arg := strings.TrimSpace(strings.TrimPrefix(line, "/remote-control"))
	switch arg {
	case "stop":
		stopRemoteControl(out, deps)
	case "status", "":
		if arg == "status" {
			remoteControlStatus(out, deps)
			return
		}
		startRemoteControl(out, deps)
	default:
		fmt.Fprintf(out, "usage: /remote-control [stop|status]\n")
	}
}

func startRemoteControl(out io.Writer, deps *replDeps) {
	if deps.remote != nil {
		fmt.Fprintf(out, "remote control already running: %s\n", deps.remote.url)
		return
	}
	// Handler is set after the server is built (SetHandler), but NewServer takes
	// it up front; the bridge's Sink is the server itself, so build the server
	// first with the bridge as handler once the bridge exists. To break the
	// cycle we construct the server, then the bridge (Sink=server), then tell the
	// server to route client frames to the bridge.
	// The connect/disconnect callbacks print a terminal notice so the operator
	// sees when a browser gains or loses remote access to this session (§7.3).
	// They run on the server's WebSocket goroutine and only write a line, so they
	// don't block.
	cfg := remotecontrol.Config{
		OnClientConnect: func(remoteAddr string) {
			fmt.Fprintf(out, "\n[remote-control] browser connected from %s\n", remoteAddr)
		},
		OnClientDisconnect: func() {
			fmt.Fprintf(out, "\n[remote-control] browser disconnected\n")
		},
	}
	srv := remotecontrol.NewServer(cfg, nil)
	bridge := remotecontrol.NewBridge(srv)
	srv.SetHandler(bridge)

	url, err := srv.Start()
	if err != nil {
		fmt.Fprintf(out, "remote control: %v\n", err)
		return
	}
	rs := &remoteSession{server: srv, bridge: bridge, url: url}
	deps.remote = rs
	if deps.tee != nil {
		deps.tee.setSecondary(bridge.OutputWriter())
	}

	fmt.Fprintf(out, "\nRemote control started. Open this URL on a device on the same network:\n\n  %s\n\n", url)
	if qr, qerr := remotecontrol.Render(url); qerr == nil {
		fmt.Fprintln(out, qr)
	}
	fmt.Fprintln(out, "Run /remote-control stop to end the session.")
}

func stopRemoteControl(out io.Writer, deps *replDeps) {
	if deps.remote == nil {
		fmt.Fprintln(out, "remote control is not running")
		return
	}
	if deps.tee != nil {
		deps.tee.setSecondary(nil)
	}
	_ = deps.remote.server.Stop(context.Background())
	deps.remote = nil
	fmt.Fprintln(out, "remote control stopped")
}

func remoteControlStatus(out io.Writer, deps *replDeps) {
	if deps.remote == nil {
		fmt.Fprintln(out, "remote control: off")
		return
	}
	state := "waiting for a browser to connect"
	if deps.remote.hasClient() {
		state = "browser connected"
	}
	fmt.Fprintf(out, "remote control: on (%s)\n  %s\n", state, deps.remote.url)
}

// Remember who submitted the turn even if the browser disconnects before
// the first tool call. A remote turn must never fall back to local stdin.
func beforeToolCall(deps replDeps, out io.Writer, fromRemote bool) agentcore.BeforeToolCallFunc {
	mgr, cwd, mu, rs := deps.trust, deps.cwd, deps.confirmMu, deps.remote
	local := trust.BeforeToolCall(mgr, cwd, deps.in, out, mu)
	if rs == nil && !fromRemote {
		return local
	}
	paired := fromRemote || rs.hasClient()
	return func(ctx context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		if !trust.SideEffectTools[call.Name] {
			return nil
		}
		if !paired && !rs.hasClient() {
			if local != nil {
				return local(ctx, call)
			}
			return nil
		}
		if mgr == nil {
			return blockToolCall(call, cwd)
		}
		if mu != nil {
			mu.Lock()
			defer mu.Unlock()
		}
		if mgr.IsTrusted(cwd) {
			return nil
		}
		if !rs.hasClient() {
			return blockToolCall(call, cwd)
		}
		summary := trust.ToolCallSummary(call)
		fmt.Fprintf(out, "\nsparrow wants to run %q — approve on the paired device…\n", call.Name)
		d, remote := rs.bridge.Confirm(ctx, call.Name, summary)
		if !remote {
			// Interrupted / cancelled before the browser answered: deny.
			return blockToolCall(call, cwd)
		}
		if d.Approve && d.Always {
			mgr.SetSessionTrust(cwd)
		}
		if !d.Approve {
			return blockToolCall(call, cwd)
		}
		return nil
	}
}

func blockToolCall(call agentcore.AgentToolCall, cwd string) *agentcore.BeforeToolCallDecision {
	msg := fmt.Sprintf("tool %q blocked: %s is not trusted (use /trust to trust this project)", call.Name, cwd)
	return &agentcore.BeforeToolCallDecision{
		Block:   true,
		Content: &agentcore.ContentList{agentcore.NewTextContent(msg)},
	}
}
