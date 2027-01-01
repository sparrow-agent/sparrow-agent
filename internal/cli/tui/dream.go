package tui

import (
	"bytes"
	"context"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/cli/dreamcmd"
	"github.com/sparrow-agent/sparrow-agent/internal/dream"
)

var (
	spawnDreamTUI = dreamcmd.SpawnSubprocess
	dreamNow      = time.Now
)

type dreamDoneMsg struct {
	background bool
	report     dream.Report
	err        error
	// ctxErr captures the parent context state at subprocess exit so a canceled
	// run (whose exec.ExitError is only "signal: killed") is distinguishable
	// from a genuine consolidation failure.
	ctxErr error
}

func (m Model) resolveDreamRoot() string {
	if m.dreamMemoryRoot != "" {
		return m.dreamMemoryRoot
	}
	if m.session != nil && m.session.memoryRoot != "" {
		return m.session.memoryRoot
	}
	return dream.ResolveMemoryRoot()
}

func (m Model) dreamConfig() dream.Config {
	return dreamcmd.NormalizeConfig(m.opts.Dream)
}

func (m Model) maybeStartBackgroundDreamCmd() tea.Cmd {
	root := m.resolveDreamRoot()
	if root == "" {
		return nil
	}
	cfg := m.dreamConfig()
	if !(dream.Scheduler{}).Due(root, m.cwd, cfg, dreamNow()) {
		return nil
	}
	cwd := m.cwd
	parent := dreamcmd.NewParentModel(context.Background(), m.live, m.creds)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), dreamcmd.RunTimeout)
		defer cancel()
		before, _ := dream.LoadState(root)
		res, err := spawnDreamTUI(ctx, cwd, false, parent)
		if err != nil {
			dream.RecordSpawnFailure(root, cwd, before, dreamNow().UTC())
		}
		return dreamDoneMsg{
			background: true,
			report:     res.Report,
			err:        err,
			ctxErr:     ctx.Err(),
		}
	}
}

func (m Model) runDreamCommand(line string) (tea.Model, tea.Cmd) {
	m.transcript.addUser(line)
	m.menu.close()
	m.fileMenu.close()
	m.syncStatusHint()
	root := m.resolveDreamRoot()
	cfg := m.dreamConfig()

	if dreamcmd.IsStatusCommand(line) {
		var buf bytes.Buffer
		dreamcmd.RenderStatus(&buf, root, cfg, dreamNow())
		m.transcript.addSystem(strings.TrimRight(buf.String(), "\n"))
		m.relayout()
		return m, nil
	}

	if m.running {
		m.transcript.addSystem("(dream unavailable while another run is in progress)")
		m.relayout()
		return m, nil
	}

	if m.session != nil && m.session.work.Plan {
		m.transcript.addSystem("/dream disabled in read-only plan mode")
		m.relayout()
		return m, nil
	}

	if m.dreamCancel != nil || dreamcmd.LockHeld(root) {
		m.transcript.addSystem("已有 dream 在运行 (a dream consolidation is already running)")
		m.relayout()
		return m, nil
	}

	dryRun := dreamcmd.HasDryRun(line)
	label := "Consolidating memory"
	if dryRun {
		label = "Analyzing memory (dry-run)"
	}

	m.invalidateScheduleTimer()
	ctx, cancel := context.WithTimeout(context.Background(), dreamcmd.RunTimeout)
	m.dreamCancel = cancel
	m.spinner.begin(time.Now(), m.thinkingLabel())
	m.spinner.pin(label)
	m.running = true
	m.relayout()

	cwd := m.cwd
	parent := dreamcmd.NewParentModel(context.Background(), m.live, m.creds)
	cmd := func() tea.Msg {
		defer cancel()
		res, err := spawnDreamTUI(ctx, cwd, dryRun, parent)
		return dreamDoneMsg{
			background: false,
			report:     res.Report,
			err:        err,
			ctxErr:     ctx.Err(),
		}
	}
	return m, tea.Batch(cmd, m.tickSpinner())
}

func (m Model) handleDreamDone(msg dreamDoneMsg) (tea.Model, tea.Cmd) {
	if msg.background {
		if msg.err == nil && !msg.report.Locked && dreamcmd.ReportHasChanges(msg.report) {
			m.transcript.addSystem(dreamcmd.RenderReportLine(msg.report))
			m.relayout()
		}
		return m, nil
	}

	m.dreamCancel = nil
	m.spinner.unpin()
	m.spinner.stop()
	m.running = false
	switch {
	case msg.ctxErr == context.Canceled:
		m.transcript.addSystem("(dream consolidation canceled)")
	case msg.ctxErr == context.DeadlineExceeded:
		m.transcript.addSystem("dream timed out: consolidation exceeded its time limit")
	case msg.err != nil:
		m.transcript.addSystem("dream failed: " + msg.err.Error())
	case msg.report.Locked:
		m.transcript.addSystem("已有 dream 在运行 (a dream consolidation is already running)")
	default:
		var buf bytes.Buffer
		dreamcmd.RenderReportTable(&buf, msg.report)
		m.transcript.addSystem(strings.TrimRight(buf.String(), "\n"))
	}

	if msg.err == nil && msg.ctxErr == nil && !msg.report.Locked && !m.quitting && !m.quitArmed && len(m.queued) > 0 {
		return m.dispatchQueued()
	}
	if len(m.queued) > 0 && !m.quitting {
		m.restoreQueuedToComposer(m.queued)
		m.queued = nil
	}
	m.relayout()
	return m, nil
}
