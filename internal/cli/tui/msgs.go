package tui

import (
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
)

// This file defines the tea.Msg types the event bridge (bridge.go) produces from
// a run's AgentEvents (US-004, SPEC 5.1). Each raw runtime signal is converted to
// exactly one of these value types so the Bubble Tea Update loop can dispatch on
// them with a plain type switch, keeping all run-time state changes on the tea
// goroutine (node #388 wires them into Model.Update). Every type is a value (not
// a pointer) so it flows through the tea.Msg (any) channel without aliasing the
// producer goroutine's state.

// textDeltaMsg carries the newest suffix of streaming assistant text — the bytes
// produced since the previous delta for the current turn (see DrainStream's
// OnText contract).
type textDeltaMsg struct{ delta string }

// turnEndMsg fires once per completed turn with the final assistant message and
// the tool results produced during it.
type turnEndMsg struct {
	msg             agentcore.AssistantMessage
	results         []agentcore.ToolResultMessage
	thoughtDuration time.Duration
}

// turnStartMsg begins one collapsible assistant activity group.
type turnStartMsg struct{}

// toolStartMsg is emitted before a tool runs. input holds the decoded call
// arguments when they are a JSON object; it is nil otherwise (the raw Args are
// an untyped any at the event layer).
type toolStartMsg struct {
	id    string
	name  string
	input map[string]any
	// batchID, batchSize and index identify the call's batch (one assistant
	// message's tool calls), how many calls it holds and this call's position in
	// it. A parallel batch starts its calls from concurrent goroutines, so the
	// messages arrive in an arbitrary order; index lets the transcript restore
	// the source order, and batchSize tells it when every call has arrived so the
	// batch's rows are settled (see transcript.addToolCard, cardRuns).
	batchID   int
	batchSize int
	index     int
}

// toolUpdateMsg carries a partial result streamed during a tool's execution.
type toolUpdateMsg struct {
	id      string
	partial string
}

// toolEndMsg is emitted when a tool finishes. ok is false when the tool reported
// an error; result is the tool's textual output; details carries the tool's
// result metadata (Details) when it reported any, e.g. edit's diff.
type toolEndMsg struct {
	id      string
	ok      bool
	result  string
	details any
}

// toolBatchEndMsg signals that all calls in an ExecuteToolCalls batch have
// completed, even if some failed before emitting ToolExecutionStartEvent.
type toolBatchEndMsg struct {
	batchID int
}

// subagentProgressMsg carries a running sub-agent's structured progress
// (translated from agentcore.SubAgentProgressEvent). id is the parent task
// tool-call id (the row key, matching the task's toolStartMsg/toolEndMsg id);
// desc is the task description (may be empty); activity is the current phase
// ("Reading"/"Editing"/…, never empty); tokens is a coarse output estimate
// (0 = unknown). Elapsed is NOT carried — the model computes it from the row's
// start time so the panel stays live without an event per frame.
type subagentProgressMsg struct {
	id       string
	desc     string
	model    string
	activity string
	tokens   int
	done     bool
}

// telemetryMsg carries the run's end-of-run telemetry summary.
type telemetryMsg struct{ ev agentcore.TelemetryEvent }

// compactionStartMsg signals that the loop is about to compact the context
// window. It pins the spinner to a "Compacting conversation…" label while the
// summarization request is in flight; compactionMsg clears it.
type compactionStartMsg struct{}

// compactionMsg signals that the loop compacted the context window. The event's
// details are not needed by the transcript, so it is a bare signal.
type compactionMsg struct{}

// runEndMsg is the final message: the run has fully drained. err is non-nil when
// the run ended in error (or was interrupted).
type runEndMsg struct{ err error }

// remoteInputMsg carries a prompt submitted from the paired remote browser
// (remote-control, #443). The listener Cmd (Model.waitRemoteInput) blocks on the
// bridge's RemoteInput channel and emits one per submission, re-issued after each
// so successive remote prompts keep arriving.
type remoteInputMsg struct {
	text   string
	source *remoteSession
}

// quitArmExpireMsg is emitted by tea.Tick when the double-Ctrl+C confirmation
// window expires. Its sequence number prevents a stale timer from disarming a
// newer Ctrl+C arm.
type quitArmExpireMsg struct{ seq int }

// copyHintExpireMsg is emitted by tea.Tick when the transient "Copied" status
// bar notice expires. Its sequence number prevents a stale timer from clearing
// a newer copy confirmation.
type copyHintExpireMsg struct{ seq int }

// fileIndexMsg delivers the asynchronously indexed workspace files for @
// completion.
type fileIndexMsg struct {
	entries []ui.FileEntry
	err     error
}

// absDirListMsg delivers a single directory listing for absolute or ~/ @-path
// completion.
type absDirListMsg struct {
	fsDir   string
	entries []ui.FileEntry
	err     error
}

// shellChunkMsg carries a streaming stdout/stderr chunk from a user-initiated !
// or !! shell command.
type shellChunkMsg struct {
	id    string
	chunk string
}

// shellDoneMsg signals that a user-initiated ! or !! shell command has exited.
type shellDoneMsg struct {
	id      string
	res     agenttool.ShellCommandResult
	exclude bool
}

// compactDoneMsg reports the outcome of a manual /compact run.
type compactDoneMsg struct {
	summary string
	err     error
}
