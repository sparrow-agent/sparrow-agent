// This file implements the generic `task` tool (US-002, #454): a general-purpose
// sub-agent the model can dispatch with a free-form prompt to fan out work in a
// single assistant message. It is a thin specialization of SubAgentTool - it
// reuses executeGoroutine's child-loop driving - configured with a generic
// system prompt (the delegated task comes from the call arguments at runtime),
// a shared concurrency semaphore, and a child tool set from which `task` itself
// is excluded (the nesting guard, wired in internal/cli/run).
package runtime

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

// DefaultMaxSubagents is the concurrency cap applied when SPARROW_MAX_SUBAGENTS is
// unset or invalid. It bounds how many task sub-agents run at once so a fan-out
// cannot overwhelm the provider rate limit.
const DefaultMaxSubagents = 4

// taskDescription is advertised to the parent model so it knows when to delegate
// work to a generic sub-agent.
const taskDescription = "Spawn an independent sub-agent on a fresh context and return its final report. Multiple calls run in parallel. Optional model/provider/connection/thinking_level override the LLM."

// taskSystemPrompt seeds every generic sub-agent's context. It is intentionally
// generic (the actual work arrives as the runtime prompt) and mirrors the
// parent agent's operating posture so a delegated task is carried out the same
// way the parent would.
const taskSystemPrompt = "You are a focused sub-agent working on one delegated task. " +
	"You have your own fresh context and the standard tool set, but you cannot spawn further sub-agents. " +
	"Complete the task fully using the tools available, then respond with a concise final report of what you did and any key findings. " +
	"Your final message is returned verbatim to the agent that dispatched you, so make it self-contained."

// taskSchema is the JSON Schema for a task invocation: a required self-contained
// prompt plus an optional short description used for status display.
var taskSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "description": {
      "type": "string",
      "description": "Short task label (3-5 words)."
    },
    "prompt": {
      "type": "string",
      "description": "Complete, self-contained task prompt."
    },
    "model": {
      "type": "string",
      "description": "Model id, alias, connection, <conn>:<model>, or '<spec> @<effort>'."
    },
    "provider": {
      "type": "string",
      "description": "Provider or connection override."
    },
    "connection": {
      "type": "string",
      "description": "Named config connection."
    },
    "thinking_level": {
      "type": "string",
      "description": "off|minimal|low|medium|high|xhigh|max."
    }
  },
  "required": ["prompt"],
  "additionalProperties": false
}`)

// TaskToolOptions configures optional working-directory anchoring and usage
// reporting for the generic `task` sub-agent tool.
type TaskToolOptions struct {
	// WorkingDir anchors the child's Environment block and AGENTS.md discovery.
	WorkingDir string
	// WorkingDirFunc, when non-nil, supplies the latest effective working
	// directory per spawn (takes precedence over WorkingDir).
	WorkingDirFunc func() string
	// OnUsage, when non-nil, is called once when each child run settles.
	OnUsage func(ctx context.Context, toolCallID, description string, usage SubAgentUsage, runErr error)
	// ResolveRunConfig, when non-nil, builds the child RunConfig from optional
	// per-call model overrides (takes precedence over factory).
	ResolveRunConfig func(req SubAgentModelRequest) (RunConfig, error)
}

// SubAgentModelRequest carries optional per-call LLM selection overrides. Empty
// fields inherit the parent's live configuration.
type SubAgentModelRequest struct {
	Model         string
	Provider      string
	Connection    string
	ThinkingLevel string
}

// NewTaskTool builds the generic `task` sub-agent tool. factory produces a fresh
// child RunConfig per spawn (reusing the parent's provider stream/model and a
// child tool registry that must exclude `task` for the nesting guard); sem is a
// shared buffered channel bounding concurrent task runs (nil disables limiting).
// The child prompt comes from the call arguments at runtime, so a single generic
// spec serves every delegated task.
func NewTaskTool(factory func() RunConfig, sem chan struct{}) *SubAgentTool {
	return NewTaskToolWithOptions(factory, sem, TaskToolOptions{})
}

// NewTaskToolWithOptions is like NewTaskTool with optional WorkingDir /
// WorkingDirFunc anchoring and OnUsage settlement reporting.
func NewTaskToolWithOptions(factory func() RunConfig, sem chan struct{}, opts TaskToolOptions) *SubAgentTool {
	return NewSubAgentTool(SubAgentSpec{
		Name:             "task",
		Description:      taskDescription,
		SystemPrompt:     taskSystemPrompt,
		Schema:           taskSchema,
		NewRunConfig:     factory,
		ResolveRunConfig: opts.ResolveRunConfig,
		Sem:              sem,
		WorkingDir:       opts.WorkingDir,
		WorkingDirFunc:   opts.WorkingDirFunc,
		OnUsage:          opts.OnUsage,
	})
}

// MaxSubagents resolves the concurrency cap for task sub-agents from
// SPARROW_MAX_SUBAGENTS: absent or unparseable yields DefaultMaxSubagents (4), and
// a parsed value below 1 is floored to 1 so the semaphore always admits at least
// one runner.
func MaxSubagents() int {
	v := strings.TrimSpace(os.Getenv("SPARROW_MAX_SUBAGENTS"))
	if v == "" {
		return DefaultMaxSubagents
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return DefaultMaxSubagents
	}
	if n < 1 {
		return 1
	}
	return n
}

// NewSubagentSemaphore builds the shared concurrency semaphore for task
// sub-agents, sized by MaxSubagents. One instance per run is created and shared
// across every task call so the cap is enforced run-wide.
func NewSubagentSemaphore() chan struct{} {
	return make(chan struct{}, MaxSubagents())
}

// activityOf maps a child sub-agent event to the display verb surfaced in a
// SubAgentProgressEvent (D-8: tool name / phase, no argument summary). A child
// ToolExecutionStartEvent maps by tool name; a TurnStartEvent (a fresh turn with
// no tool in progress) maps to "Thinking". Every other event maps to "" so the
// caller emits nothing — progress is reported only at these activity boundaries,
// keeping event volume proportional to the child's tool calls rather than its
// text deltas (D-7).
func activityOf(ev agentcore.AgentEvent) string {
	switch e := ev.(type) {
	case agentcore.ToolExecutionStartEvent:
		switch e.ToolName {
		case "read":
			return "Reading"
		case "edit", "write":
			return "Editing"
		case "bash":
			return "Running bash"
		case "grep", "find", "ls":
			return "Searching"
		case "webfetch":
			return "Fetching"
		default:
			return ""
		}
	case agentcore.TurnStartEvent:
		return "Thinking"
	default:
		return ""
	}
}

// estimateTokens gives a coarse output-token estimate from a running character
// count of the child's streamed text (~4 chars per token). It rides along on
// each progress event as a rough "↓ tokens" figure; 0 means unknown (no text
// streamed yet).
func estimateTokens(chars int) int {
	if chars <= 0 {
		return 0
	}
	return chars / 4
}

type taskHooksKey struct{}

// Bind the final per-turn authorization and audit callbacks to this dispatch.
// No mutation of a shared tool or Env. SDK factories can supply their own
// callbacks and must not run the same gate twice.
func withTaskHooks(ctx context.Context, parent RunConfig) context.Context {
	before, after, stop := parent.Batch.BeforeToolCall, parent.Batch.AfterToolCall, parent.ConfigureTaskStop
	if before == nil && after == nil && stop == nil {
		return ctx
	}
	return context.WithValue(ctx, taskHooksKey{}, func(child *RunConfig) {
		if child.Batch.BeforeToolCall == nil {
			child.Batch.BeforeToolCall = before
		}
		if child.Batch.AfterToolCall == nil {
			child.Batch.AfterToolCall = after
		}
		if stop != nil {
			stop(child)
		}
	})
}
