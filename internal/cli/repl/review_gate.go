package repl

import (
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
)

func newREPLReviewGate(cfg config.ReviewConfig, mgr *trust.Manager, cwd string, ws *run.WorkspaceSession, reg *agenttool.ToolRegistry) *run.ReviewGateSession {
	var tools []agentcore.AgentTool
	if reg != nil {
		tools = reg.List()
	}
	toolRoot := cwd
	if ws != nil && ws.ToolRoot() != "" {
		toolRoot = ws.ToolRoot()
	}
	return run.NewReviewGateSession(cfg.IsEnabled(), cfg.EffectiveLevel(), toolRoot, run.SnapshotRecorderFromTools(tools), func() bool {
		return mgr != nil && mgr.IsTrusted(cwd)
	})
}
