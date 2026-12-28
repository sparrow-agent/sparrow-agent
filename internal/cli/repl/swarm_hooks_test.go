package repl

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
)

func TestStreamRunPropagatesHookAfterWatchInputWrap(t *testing.T) {
	p := &replProvider{reply: "ok"}
	deps, _ := newTestDeps(t, p)
	// Ensure runREPL/streamRun uses our deps directly (not internal copies).
	var capturedBefore agentcore.BeforeToolCallFunc
	var capturedAfter agentcore.AfterToolCallFunc
	hookCalled := false
	deps.setSubagentHooks = func(b agentcore.BeforeToolCallFunc, a agentcore.AfterToolCallFunc) {
		hookCalled = true
		capturedBefore, capturedAfter = b, a
	}
	// Untrusted workspace with a real trust manager -> BeforeToolCall gate is
	// non-nil and watchRunInput wraps it with inputMu serialization.
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	mgr, err := trust.NewManager(trust.DefaultPath())
	if err != nil {
		t.Fatalf("trust.NewManager: %v", err)
	}
	deps.trust = mgr
	deps.in = bufio.NewReader(strings.NewReader("n\n")) // answer "no" to confirmation prompt
	deps.cwd = t.TempDir()
	var out bytes.Buffer
	streamRun(context.Background(), &out, &deps, "say hi", false)
	if !hookCalled || capturedBefore == nil {
		t.Fatalf("expected setSubagentHooks to capture non-nil BeforeToolCall gate during streamRun (called=%v)", hookCalled)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = capturedBefore(ctx, agentcore.AgentToolCall{Name: "bash"})
		if capturedAfter != nil {
			_ = capturedAfter(ctx, agentcore.AgentToolCall{Name: "bash"}, agentcore.AgentToolResult{}, false)
		}
	}()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("captured worker hook deadlocked (inputMu/reader wrap broken)")
	}
}
