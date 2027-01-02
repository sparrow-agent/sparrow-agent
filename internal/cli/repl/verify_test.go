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

func TestREPLUnportedReviewPrompts(t *testing.T) {
	p := &replProvider{reply: "unexpected"}
	deps, _ := newTestDeps(t, p)
	deps.cwd = t.TempDir()
	var out bytes.Buffer
	lines := "回放最近 30 组历史改动\n把这次修复精简成 small.patch\n从检查点 price 继续修复负数价格，文件是 price.go\n验收助手，把最近的 12 组历史改动再跑一遍\n/exit\n"
	if err := runREPL(strings.NewReader(lines), &out, deps); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/bench 尚未移植", "/cause 尚未移植", "/auto 检查点保存与恢复尚未移植", "没有执行验收"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in output:\n%s", want, out.String())
		}
	}
	if p.calls != 0 || len(deps.agentCtx.Messages) != 0 {
		t.Errorf("unported prompts started a model turn: calls=%d messages=%d", p.calls, len(deps.agentCtx.Messages))
	}
}
