package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

// ShellCommandUsage is shown when the user submits a bare "!" or "!!".
const ShellCommandUsage = "usage: !<command> (or !!<command> for local-only shell)"

// ParseShellCommand parses a user-entered shell shortcut (!<cmd> or !!<cmd>).
// A single "!" runs the command locally and adds its bounded output to the
// conversation context; a double "!!" is a pure local shell escape (mirroring
// Claude Code / Codex and upstream pigo's "!") whose output is never sent to
// the model or persisted in the session. Leading whitespace is ignored.
// Markdown image references (![alt](path)) are not treated as shell commands.
// When ok is true and cmd is empty, the user submitted a bare "!" or "!!".
func ParseShellCommand(input string) (cmd string, excludeFromContext bool, ok bool) {
	trimmed := strings.TrimSpace(input)
	if !strings.HasPrefix(trimmed, "!") || strings.HasPrefix(trimmed, "![") {
		return "", false, false
	}
	if strings.HasPrefix(trimmed, "!!") {
		return strings.TrimSpace(trimmed[2:]), true, true
	}
	return strings.TrimSpace(trimmed[1:]), false, true
}

// FormatShellContextMessage formats a user-executed shell command and its
// output for injection into the conversation context.
func FormatShellContextMessage(res agenttool.ShellCommandResult) string {
	statusAttr := ""
	switch {
	case res.Canceled:
		statusAttr = ` status="canceled"`
	case res.TimedOut:
		statusAttr = ` status="timed-out"`
	}

	output := strings.TrimRight(res.Output, "\r\n")
	if output == "" {
		if res.Err != nil && !res.Canceled && !res.TimedOut && res.ExitCode < 0 {
			output = res.Err.Error()
		} else {
			output = "(no output)"
		}
	}

	return fmt.Sprintf(
		"User executed a shell command in the working directory:\n<bash-input>\n%s\n</bash-input>\n<bash-output exit-code=%q%s>\n%s\n</bash-output>",
		res.Command,
		fmt.Sprintf("%d", res.ExitCode),
		statusAttr,
		output,
	)
}

// ShellContextUserMessage builds the UserMessage appended to AgentContext when
// a user runs a `!command` whose output should be visible to subsequent LLM turns.
func ShellContextUserMessage(res agenttool.ShellCommandResult) agentcore.UserMessage {
	return agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(FormatShellContextMessage(res))},
		Timestamp: time.Now().UnixMilli(),
	}
}
