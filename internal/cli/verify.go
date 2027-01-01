package cli

import (
	"context"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/review"
)

// IsVerify reports whether a slash line invokes the built-in /verify command.
func IsVerify(line string) bool {
	f := strings.Fields(line)
	return len(f) > 0 && f[0] == "/verify"
}

// CanVerifyProject reports whether the workspace is trusted and the bash tool
// (needed by project test suites) is available in this session.
func CanVerifyProject(h Host) bool {
	if h.Trust() == nil || !h.Trust().IsTrusted(h.Cwd()) || h.Registry() == nil {
		return false
	}
	tool, ok := h.Registry().Get("bash")
	if !ok {
		return false
	}
	_, ok = tool.(*agenttool.BashTool)
	return ok
}

// Verify runs a manual /verify command against the session's standalone
// AcceptanceEngine. It never starts a model turn and never mutates chat history.
// readOnly (plan mode) allows only `/verify --last`. Passing a non-nil engine
// keeps this decoupled from cli.Host so fake Host implementations need no changes.
func Verify(ctx context.Context, h Host, engine *review.AcceptanceEngine, line string, planActive bool) string {
	if engine == nil {
		return "Verification unavailable: no active session."
	}
	args := strings.Fields(line)
	if len(args) == 4 && args[0] == "/verify" && args[1] == "--deep" && args[2] == "--agent" && !strings.HasPrefix(args[3], "-") {
		return engine.VerifyWithReviewer(ctx, h.Header().ID, "/verify --deep", CanVerifyProject(h), planActive, run.IndependentReviewer(args[3]))
	}
	return engine.Verify(ctx, h.Header().ID, line, CanVerifyProject(h), planActive)
}
