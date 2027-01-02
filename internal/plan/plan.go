// Package plan holds shared, client-agnostic Plan mode primitives: collaboration
// mode values, persisted state encoding/decoding, fail-closed read-only tool
// filtering, and turn draft extraction.
package plan

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/session"
)

// Mode identifies the active collaboration mode.
type Mode string

const (
	ModeDefault Mode = "default"
	ModePlan    Mode = "plan"
)

// ReadOnlyInstruction is the ephemeral system-reminder injected on Plan mode
// turns. It is never persisted into conversation history.
const ReadOnlyInstruction = "Read-only planning. Use only the available read-only inspection tools. When your plan is ready, call submit_plan with a self-contained Markdown implementation plan for user approval. Do not implement it. You may answer clarifying questions in plain text without calling submit_plan."

// ReadOnlyInstructionAskUserGuidance is appended to ReadOnlyInstruction only
// when the concrete built-in ask_user tool is available in the active tool set.
const ReadOnlyInstructionAskUserGuidance = " If key requirement ambiguity would materially change the implementation plan, call ask_user with 1 to 3 concise clarifying questions before submitting your plan; for minor details, make reasonable assumptions and state them in the plan."

// ReadOnlyInstructionForTools returns the Plan mode reminder tailored to the
// active read-only tool slice so ask_user is only referenced when available.
func ReadOnlyInstructionForTools(tools []agentcore.AgentTool) string {
	if agenttool.AskUserToolFromTools(tools) != nil {
		return ReadOnlyInstruction + ReadOnlyInstructionAskUserGuidance
	}
	return ReadOnlyInstruction
}

// PersistedState is the JSON payload stored under session.PlanStateCustomType.
type PersistedState struct {
	Mode                 Mode   `json:"mode"`
	Draft                string `json:"draft,omitempty"`
	DraftStale           bool   `json:"draftStale,omitempty"`
	DraftStructured      bool   `json:"draftStructured,omitempty"`
	UserOverrodeModel    bool   `json:"userOverrodeModel,omitempty"`
	UserOverrodeThinking bool   `json:"userOverrodeThinking,omitempty"`
}

// FormatApprovedPlanMessage builds the self-contained user message persisted
// when a plan draft is approved for execution.
func FormatApprovedPlanMessage(draft, oldSessionID string) string {
	var b strings.Builder
	b.WriteString("Implement the following approved plan.\n")
	if id := strings.TrimSpace(oldSessionID); id != "" {
		b.WriteString("Originating planning session: ")
		b.WriteString(id)
		b.WriteByte('\n')
	}
	b.WriteString("\n<approved_plan>\n")
	b.WriteString(strings.TrimSpace(draft))
	b.WriteString("\n</approved_plan>")
	return b.String()
}

// ValidMode reports whether m is a recognized collaboration mode.
func ValidMode(m Mode) bool {
	return m == ModeDefault || m == ModePlan
}

// NormalizeMode maps empty mode values to ModeDefault.
func NormalizeMode(m Mode) Mode {
	if m == "" {
		return ModeDefault
	}
	return m
}

// EncodeState marshals st as JSON suitable for session.CustomData.Data.
func EncodeState(st PersistedState) (json.RawMessage, error) {
	st.Mode = NormalizeMode(st.Mode)
	if !ValidMode(st.Mode) {
		return nil, fmt.Errorf("plan: invalid collaboration mode %q", st.Mode)
	}
	b, err := json.Marshal(st)
	if err != nil {
		return nil, fmt.Errorf("plan: marshal state: %w", err)
	}
	return b, nil
}

// DecodeState unmarshals raw JSON produced by EncodeState. An empty mode is
// normalized to ModeDefault; unknown non-empty modes return an error.
func DecodeState(raw json.RawMessage) (PersistedState, error) {
	var st PersistedState
	if len(raw) == 0 {
		st.Mode = ModeDefault
		return st, nil
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return PersistedState{}, fmt.Errorf("plan: unmarshal state: %w", err)
	}
	st.Mode = NormalizeMode(st.Mode)
	if !ValidMode(st.Mode) {
		return PersistedState{}, fmt.Errorf("plan: invalid collaboration mode %q", st.Mode)
	}
	return st, nil
}

// ResolveFromPath scans a root->leaf branch path and returns the last valid
// persisted plan state along the branch. Malformed entries are ignored so
// older or damaged custom entries cannot block session loading.
func ResolveFromPath(entries []session.Entry) (PersistedState, bool) {
	var (
		resolved PersistedState
		found    bool
	)
	for _, e := range entries {
		if e.Type != session.EntryTypeCustom || e.Custom == nil || e.Custom.CustomType != session.PlanStateCustomType {
			continue
		}
		st, err := DecodeState(e.Custom.Data)
		if err != nil {
			continue
		}
		resolved = st
		found = true
	}
	if !found {
		return PersistedState{Mode: ModeDefault}, false
	}
	return resolved, true
}

// IsReadOnlyTool enforces a fail-closed allowlist for Plan mode. Only the
// built-in read/grep/find/ls/git_inspect tools, the concrete built-in
// *agenttool.AskUserTool, and tools explicitly implementing ReadOnlySemantic()
// returning true are permitted. Custom tools named "ask_user" remain blocked.
func IsReadOnlyTool(t agentcore.AgentTool) bool {
	if t == nil {
		return false
	}
	switch t.(type) {
	case *agenttool.ReadTool, *agenttool.GrepTool, *agenttool.FindTool, *agenttool.LsTool, *agenttool.GitInspectTool, *agenttool.AskUserTool:
		return true
	default:
		ro, ok := t.(interface{ ReadOnlySemantic() bool })
		return ok && ro.ReadOnlySemantic()
	}
}

// FilterReadOnlyTools returns the Plan mode read-only tool slice and a fresh
// ToolRegistry narrowed to those tools. fallback is invoked only when active is
// non-empty and filtering removed every tool (matching PlanModeTools behavior
// so explicit empty tool sets or WithoutTools are never widened).
func FilterReadOnlyTools(active []agentcore.AgentTool, fallback func() []agentcore.AgentTool) ([]agentcore.AgentTool, *agenttool.ToolRegistry) {
	filtered := make([]agentcore.AgentTool, 0, len(active))
	for _, t := range active {
		if IsReadOnlyTool(t) {
			filtered = append(filtered, t)
		}
	}
	if len(active) > 0 && len(filtered) == 0 && fallback != nil {
		for _, t := range fallback() {
			if IsReadOnlyTool(t) {
				filtered = append(filtered, t)
			}
		}
	}
	reg := agenttool.NewToolRegistry()
	for _, t := range filtered {
		_ = reg.Register(t)
	}
	return filtered, reg
}

// ExtractTurnDraft captures a completed text-only assistant turn as a plan
// draft. Turns with tool calls, aborted/error/length stop reasons, or blank
// text do not update the draft.
func ExtractTurnDraft(turn agentcore.TurnEndEvent) (string, bool) {
	a := turn.Message
	if len(a.ToolCalls()) > 0 {
		return "", false
	}
	switch a.StopReason {
	case agentcore.StopReasonAborted, agentcore.StopReasonError, agentcore.StopReasonLength:
		return "", false
	}
	draft := strings.TrimSpace(agentcore.ContentToText(a.Content))
	if draft == "" {
		return "", false
	}
	return draft, true
}
