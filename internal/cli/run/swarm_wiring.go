package run

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/swarm"
)

// SwarmFromTools returns the swarm.Manager backing the run's `swarm` tool, or
// nil when swarm is not wired into this tool set (e.g. --no-tools or filtered
// out by tool policy).
func SwarmFromTools(tools []agentcore.AgentTool) *swarm.Manager {
	for _, t := range tools {
		if st, ok := t.(*swarm.SwarmTool); ok {
			return st.Manager()
		}
	}
	return nil
}

// EnsureSwarmTool appends mgr.Tool() to tools on demand when mgr is non-nil and
// SwarmFromTools(tools) is nil, returning the updated slice and whether it was
// added. Used when /swarm launches under a tool_profile that hides swarm from
// ordinary turns.
func EnsureSwarmTool(tools []agentcore.AgentTool, mgr *swarm.Manager) ([]agentcore.AgentTool, bool) {
	if mgr == nil || SwarmFromTools(tools) != nil {
		return tools, false
	}
	return append(tools, mgr.Tool()), true
}

// RegisterSwarmCommand installs the `/swarm` built-in slash command bound to the
// manager backing tools (nil manager yields an explicit unavailable message).
func RegisterSwarmCommand(reg *runtime.SlashRegistry, tools []agentcore.AgentTool) {
	swarm.RegisterCommand(reg, SwarmFromTools(tools))
}

// CloseSwarm stops and joins all swarm workers and their background Bash jobs,
// cleans worker worktrees non-destructively, and writes any retained
// worktree/branch paths to w (w == nil discards notes).
func (e *Env) CloseSwarm(w io.Writer) {
	if e == nil || e.Swarm == nil {
		return
	}
	e.Swarm.Close()
	if w != nil {
		for _, note := range e.Swarm.CloseNotes() {
			fmt.Fprintln(w, "swarm retained work:", note)
		}
	}
}

// buildSwarmWorkerRunConfig builds a worker's RunConfig with parent approval
// hooks (BeforeToolCall/AfterToolCall A1 confirmation + Hooks), compaction
// settings, worker-private Bash job cleanup, resolved LLM stream/credentials and
// policy-filtered tools rooted at workDir.
// swarmWorkerAllowedTools computes the exact worker tool set shared by
// agentCtx.Tools (via Manager.ToolFilter) and the worker RunConfig registry.
// Never includes task/swarm; when SDK Session.SetTools (sub.hasToolOverride)
// narrowed the session tools, workers intersect with overrideTools NAMES so
// SetTools cannot be bypassed (while still building workDir-rooted instances);
// CLI ApplyToolPolicy runs last (including on the appended BoardTool).
func swarmWorkerAllowedTools(sub *subagentRuntimeConfig, tools []agentcore.AgentTool, policy ToolPolicy) []agentcore.AgentTool {
	var overrideNames map[string]bool
	if sub != nil {
		sub.mu.RLock()
		if sub.hasToolOverride {
			overrideNames = make(map[string]bool, len(sub.overrideTools))
			for _, t := range sub.overrideTools {
				if n := normalizeToolName(t.Name()); n != "task" && n != "swarm" && n != "ask_user" {
					overrideNames[n] = true
				}
			}
		}
		sub.mu.RUnlock()
	}
	filtered := make([]agentcore.AgentTool, 0, len(tools))
	for _, t := range tools {
		name := normalizeToolName(t.Name())
		if name == "task" || name == "swarm" || name == "ask_user" {
			continue
		}
		if overrideNames != nil && !overrideNames[name] {
			continue
		}
		filtered = append(filtered, t)
	}
	return ApplyToolPolicy(filtered, policy)
}

func buildSwarmWorkerRunConfig(sub *subagentRuntimeConfig, workDir string, llm swarm.ResolvedLLM, workerTools []agentcore.AgentTool, policy ToolPolicy, parentTools []agentcore.AgentTool) runtime.RunConfig {
	// Defense in depth: same filter as Manager.ToolFilter so agentCtx.Tools and
	// registry match, and BoardTool honors SetTools + CLI policy.
	workerTools = swarmWorkerAllowedTools(sub, workerTools, policy)

	sub.mu.RLock()
	cs := sub.compaction
	before := sub.beforeToolCall
	after := sub.afterToolCall
	subTemp := cloneFloatPtrRun(sub.temperature)
	subTopP := cloneFloatPtrRun(sub.topP)
	subCW := sub.contextWindow
	subWD := sub.workingDir
	sub.mu.RUnlock()

	// Share parent snapshot recorder only when worker edits the same directory
	// (inherit mode) so version checks and gate invalidation see worker edits;
	// isolated worktree workers get their own snapshot recorder.
	sameDir := filepath.Clean(workDir) == filepath.Clean(subWD)
	snap := SnapshotRecorderFromTools(parentTools)
	if !sameDir || snap == nil {
		snap = agenttool.NewFileSnapshotRecorder()
		if !sameDir {
			snap.EnableGit(workDir)
		}
	}
	for _, tool := range workerTools {
		switch t := tool.(type) {
		case *agenttool.ReadTool:
			t.Snap = snap
		case *agenttool.WriteTool:
			t.Snap = snap
			if !sameDir {
				t.ExtraRoots = nil
			}
		case *agenttool.EditTool:
			t.Snap = snap
			if !sameDir {
				t.ExtraRoots = nil
			}
		case *agenttool.BashTool:
			t.Snap = snap
		}
	}
	if inherited := agenttool.CollectAllowedReadRoots(parentTools); len(inherited) > 0 {
		agenttool.AllowReadRoots(workerTools, inherited...)
	}

	temp, topP := entrySamplingParams(llm.Entry, llm.ThinkingLevel)
	if temp == nil {
		temp = subTemp
	}
	if topP == nil {
		topP = subTopP
	}
	cw := llm.ContextWindow
	if cw <= 0 {
		cw = subCW
	}
	var cleanup func()
	if childJobs := BashJobStoreFromTools(workerTools); childJobs != nil {
		cleanup = childJobs.KillAll
	}

	return runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         llm.Model,
			Provider:      llm.ProviderName,
			ThinkingLevel: llm.ThinkingLevel,
			Temperature:   temp,
			TopP:          topP,
			Stream:        llm.Stream,
			GetAPIKey:     llm.GetAPIKey,
			ContextWindow: cw,
			Compaction:    cs,
		},
		Batch: agenttool.BatchConfig{
			ToolExecutorConfig: agenttool.ToolExecutorConfig{
				Registry:       ToolRegistry(workerTools),
				BeforeToolCall: before,
				AfterToolCall:  after,
			},
		},
		Cleanup: cleanup,
	}
}
