// Package hooks implements sparrow's user-extensible lifecycle hook system: a
// config-driven way to run shell commands at agent lifecycle points (tool
// calls, prompt submission, session start/end, etc.) without writing Go or
// compiling a plugin. It is a leaf package depending only on the standard
// library, so it can be composed into the runtime/cli layers without creating
// an import cycle.
//
// This file defines the configuration types and their validation. A hook is a
// shell command ("command"), a single tool-free model completion ("prompt"), or
// a restricted read-only sub-agent ("agent"); a matcher binds a group of hooks
// to an event (and, for tool events, a tool-name pattern); a HookSet maps each
// event type to its matchers. The types carry JSON and TOML tags so they can
// live in config.json and config.toml [hooks].
package hooks

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

// DefaultTimeoutSeconds is the per-hook execution timeout when HookConfig.Timeout
// is nil (FR-11). A slow or hung hook is killed after this many seconds and
// treated as a failure (fail-open for blocking hooks).
const DefaultTimeoutSeconds = 60

// Hook types: "command" runs a shell command and is the default when Type is
// empty; "prompt" runs one isolated model completion; "agent" runs a restricted
// read-only sub-agent that answers with the same decision JSON.
const (
	CommandType = "command"
	PromptType  = "prompt"
	AgentType   = "agent"
)

// EventTypes lists the lifecycle hook events in canonical display order.
var EventTypes = []string{
	"PreToolUse",
	"PostToolUse",
	"UserPromptSubmit",
	"Stop",
	"SubagentStop",
	"SessionStart",
	"SessionEnd",
	"PreCompact",
	"Notification",
}

// HookConfig is a single hook. Command is required for "command" hooks and
// Prompt is required for "prompt" and "agent" hooks.
type HookConfig struct {
	Type    string `json:"type" toml:"type"`
	Command string `json:"command,omitempty" toml:"command,omitempty"`
	Prompt  string `json:"prompt,omitempty" toml:"prompt,omitempty"`
	Timeout *int   `json:"timeout,omitempty" toml:"timeout,omitempty"`
}

// HookMatcherConfig binds a group of hooks to a matcher. An empty (or "*")
// matcher applies to every trigger of the event; otherwise it is matched
// against the tool name (see matcher.go).
type HookMatcherConfig struct {
	Matcher string       `json:"matcher,omitempty" toml:"matcher,omitempty"`
	Hooks   []HookConfig `json:"hooks" toml:"hooks"`
}

// HookSet maps an event type (e.g. "PreToolUse") to its matcher list. It is
// the shape stored in a ConfigLayer and in the resolved Config.
type HookSet map[string][]HookMatcherConfig

// TimeoutSeconds returns the effective timeout for the hook: its own Timeout
// when set to a positive value, otherwise DefaultTimeoutSeconds. A non-positive
// override is ignored so a misconfigured 0/negative value cannot disable the
// timeout guard.
func (h HookConfig) TimeoutSeconds() int {
	if h.Timeout != nil && *h.Timeout > 0 {
		return *h.Timeout
	}
	return DefaultTimeoutSeconds
}

// EffectiveType returns the normalized hook type, defaulting to "command".
func (h HookConfig) EffectiveType() string {
	t := strings.ToLower(strings.TrimSpace(h.Type))
	if t == "" {
		return CommandType
	}
	return t
}

// Validate reports whether the hook is well-formed. Invalid hooks are skipped
// with a warning by MatchHooks rather than executed.
func (h HookConfig) Validate() error {
	switch h.EffectiveType() {
	case CommandType:
		if strings.TrimSpace(h.Command) == "" {
			return errors.New("hook command must not be empty")
		}
	case PromptType, AgentType:
		if strings.TrimSpace(h.Prompt) == "" {
			return fmt.Errorf("hook type %q requires a non-empty prompt", h.EffectiveType())
		}
	default:
		return fmt.Errorf("hook type must be \"command\", \"prompt\", or \"agent\" (got %q)", h.Type)
	}
	return nil
}

// warnf writes a formatted warning to w when w is non-nil. Hook failures and
// misconfigurations are surfaced this way (mirroring plugin.EventNotifier's
// warnLog) so a bad hook never interrupts the agent.
func warnf(w io.Writer, format string, args ...any) {
	if w == nil {
		return
	}
	fmt.Fprintf(w, format, args...)
}
