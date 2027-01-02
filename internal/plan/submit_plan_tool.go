package plan

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

// SubmitPlanToolName is the built-in tool name used in Plan mode to submit a
// structured implementation plan draft without letting plain-text discussion
// overwrite it.
const SubmitPlanToolName = "submit_plan"

// SubmitPlanTool records a structured implementation plan draft and terminates
// the current planning run. It declares ReadOnlySemantic() == true so it
// passes Plan mode's read-only allowlist without triggering approval prompts.
type SubmitPlanTool struct {
	OnSubmit func(toolCallID, planText, summary string) error
}

type submitPlanArgs struct {
	Plan    string `json:"plan"`
	Summary string `json:"summary"`
}

func (t *SubmitPlanTool) Name() string { return SubmitPlanToolName }

func (t *SubmitPlanTool) Description() string {
	return "Submit the finalized, self-contained Markdown implementation plan for user approval. " +
		"Call this tool only when your plan is complete and ready for review; answering clarifying " +
		"questions in plain text will not overwrite a previously submitted plan."
}

func (t *SubmitPlanTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "plan": {"type": "string", "description": "Self-contained Markdown implementation plan"},
    "summary": {"type": "string", "description": "Optional concise summary of the proposed plan"}
  },
  "required": ["plan"],
  "additionalProperties": false
}`)
}

func (t *SubmitPlanTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

// ReadOnlySemantic marks submit_plan as free of filesystem/shell side effects.
func (t *SubmitPlanTool) ReadOnlySemantic() bool { return true }

func (t *SubmitPlanTool) Execute(_ context.Context, id string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	var a submitPlanArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return toolErrorResult(fmt.Sprintf("submit_plan: invalid arguments: %v", err)), nil
	}
	planText := strings.TrimSpace(a.Plan)
	if planText == "" {
		return toolErrorResult("submit_plan: plan must not be empty"), nil
	}
	summary := strings.TrimSpace(a.Summary)
	if t.OnSubmit != nil {
		if err := t.OnSubmit(id, planText, summary); err != nil {
			return toolErrorResult(fmt.Sprintf("submit_plan: %v", err)), nil
		}
	}
	terminate := true
	msg := "Plan draft submitted for user approval."
	if summary != "" {
		msg = "Plan draft submitted for user approval: " + summary
	}
	return agentcore.AgentToolResult{
		Content:   agentcore.ContentList{agentcore.NewTextContent(msg)},
		Terminate: &terminate,
	}, nil
}

func toolErrorResult(text string) agentcore.AgentToolResult {
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(text)},
		IsError: true,
	}
}
