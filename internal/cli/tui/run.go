package tui

import (
	"context"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
)

// RunResult reports the session left behind by a clean TUI exit so the CLI can
// print a resume hint. SessionID is the id the TUI ran (fresh or resumed);
// Resumable is false for a fresh session that exited before any turn persisted a
// file to the store, where `sparrow --resume <id>` would fail.
type RunResult struct {
	SessionID        string
	Resumable        bool
	WorkspaceSummary string
}

// ResumeHint returns the command block shown after leaving the TUI, or "" when
// the session is not resumable. The leading blank line separates the hint from
// the restored terminal scrollback.
func (r RunResult) ResumeHint() string {
	if !r.Resumable || r.SessionID == "" {
		return ""
	}
	return fmt.Sprintf("\nTo resume this session:\nsparrow --resume %s\n", r.SessionID)
}

// Run starts the full-screen TUI and blocks until the user quits (double
// Ctrl+C, Ctrl+D on empty idle input, or /exit) or the program errors. It is
// the alt-screen counterpart to repl.Run:
// cmd/sparrow's dispatch calls it on the (no prompt + TTY + no --no-tui) path and
// maps its error to the process exit code. The alt-screen is entered/left via
// the View returned by the root Model, so a clean return here restores the
// terminal to the user's prior scrollback.
func Run(opts Options) (RunResult, error) {
	// Assemble the session (store, resume-or-fresh context, live config) before
	// entering the alt-screen, mirroring repl.Run: a store/resume failure is a
	// clean pre-launch error rather than a broken interactive session.
	s, history, err := newRunSession(opts)
	if err != nil {
		if opts.Workspace != nil {
			wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, _ = opts.Workspace.Close(wctx, false)
			cancel()
		}
		return RunResult{}, err
	}
	defer func() {
		// Read the current tracker field at exit: session switches replace the
		// tracker via Rebind after this defer is registered.
		if s.subagentTracker != nil {
			s.subagentTracker.Close()
		}
	}()
	if jobs := run.BashJobStoreFromTools(opts.Tools); jobs != nil {
		defer jobs.KillAll()
	}
	p := tea.NewProgram(newModelWithSession(opts, s, history))
	_, err = p.Run()
	wsSummary := ""
	if opts.Workspace != nil {
		wctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		wsSummary, _ = opts.Workspace.Close(wctx, false)
		cancel()
	}
	if err != nil {
		return RunResult{}, err
	}
	res := s.runResult()
	res.WorkspaceSummary = wsSummary
	return res, nil
}
