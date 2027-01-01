package cli

import (
	"bytes"
	"context"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/behaviorcmd"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/review"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// ReviewCommands are intercepted by both interactive frontends before prompt
// expansion. Only commands with a local implementation are registered.
var ReviewCommands = []runtime.SlashCommand{
	{Name: "verify", ArgumentHint: "[--deep [--agent CONNECTION] | --diff | --last | --status]", Description: "verify changes, compare the baseline or inspect settings and evidence. --agent sends source excerpts"},
	{Name: "behavior", ArgumentHint: "diff|bisect|shrink BASE TARGET", Description: "compare Git revisions and their test behavior without a model turn"},
}

// ReviewCommand reports the local review command a line invokes, either as an
// explicit slash command or as a standalone Chinese request.
func ReviewCommand(line string) string {
	if !strings.HasPrefix(strings.TrimSpace(line), "/") {
		return naturalReview(line).command
	}
	fields := strings.Fields(line)
	if len(fields) > 0 {
		for _, command := range ReviewCommands {
			if fields[0] == "/"+command.Name {
				return fields[0]
			}
		}
	}
	return ""
}

// RunReview executes an intercepted review command without starting a model
// turn. Natural-language requests are translated to their fixed local command
// first and the translation is echoed in the result.
func RunReview(ctx context.Context, h Host, engine *review.AcceptanceEngine, line string, planActive bool) string {
	if req := naturalReview(line); req.command != "" {
		if req.hint != "" {
			return req.hint
		}
		translated := strings.Join(append([]string{req.command}, req.args...), " ")
		return translated + "\n" + runReviewCommand(ctx, h, engine, translated, planActive)
	}
	return runReviewCommand(ctx, h, engine, line, planActive)
}

func runReviewCommand(ctx context.Context, h Host, engine *review.AcceptanceEngine, line string, planActive bool) string {
	name := ReviewCommand(line)
	if name == "/verify" {
		return Verify(ctx, h, engine, line, planActive)
	}
	args, err := runtime.SplitArgs(strings.TrimPrefix(strings.TrimSpace(line), name))
	if err != nil {
		return name + ": " + err.Error()
	}
	out := &limitWriter{max: 64 << 10}
	behaviorcmd.Session(ctx, h.Cwd(), name, args, CanVerifyProject(h), planActive, out)
	return strings.TrimSpace(out.String())
}

// limitWriter keeps only the first max bytes so a chatty local command cannot
// grow an unbounded buffer in the interactive transcript.
type limitWriter struct {
	buf bytes.Buffer
	max int
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); room > 0 {
		if len(p) > room {
			w.buf.Write(p[:room])
		} else {
			w.buf.Write(p)
		}
	}
	return len(p), nil
}

func (w *limitWriter) String() string { return w.buf.String() }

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
// readOnly (plan mode) allows only `/verify --last` and `/verify --status`.
// Passing a non-nil engine keeps this decoupled from cli.Host so fake Host
// implementations need no changes.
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
