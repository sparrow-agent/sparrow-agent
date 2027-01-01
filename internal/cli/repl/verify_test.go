package repl

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/review"
)

func TestREPLVerifyLocalCommand(t *testing.T) {
	p := &replProvider{reply: "unexpected"}
	deps, _ := newTestDeps(t, p)
	deps.cwd = t.TempDir()
	var out bytes.Buffer
	if err := runREPL(strings.NewReader("/verify --last\n/verify --deep --diff\n/verify\n/exit\n"), &out, deps); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"No verification report", "usage: /verify", "trusted project"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in output:\n%s", want, out.String())
		}
	}
	if p.calls != 0 || len(deps.agentCtx.Messages) != 0 {
		t.Errorf("/verify started a model turn: calls=%d messages=%d", p.calls, len(deps.agentCtx.Messages))
	}
}

func TestREPLVerifySharesEngineWithPrompts(t *testing.T) {
	p := &replProvider{reply: "ok"}
	deps, _ := newTestDeps(t, p)
	deps.cwd = t.TempDir()
	engine := review.NewAcceptanceEngine(review.GateConfig{Cwd: deps.cwd, ManualOnly: true})
	deps.acceptEngine = engine
	// Engine session tracking starts on user runs; --last on a fresh session reports no report.
	if got := deps.acceptEngine.Verify(t.Context(), deps.header.ID, "/verify --last", false, true); !strings.Contains(got, "No verification report") {
		t.Fatalf("unexpected initial report: %s", got)
	}
}
