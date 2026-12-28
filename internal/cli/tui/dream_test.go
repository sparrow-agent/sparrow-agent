package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/cli/dreamcmd"
	"github.com/sparrow-agent/sparrow-agent/internal/dream"
)

func runDreamBatch(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	if cmd == nil {
		return nil
	}
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		return []tea.Msg{msg}
	}
	var out []tea.Msg
	for _, sub := range batch {
		if sub == nil {
			continue
		}
		ch := make(chan tea.Msg, 1)
		go func(c tea.Cmd) { ch <- c() }(sub)
		select {
		case got := <-ch:
			if got != nil {
				out = append(out, got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for dream batch subcommand")
		}
	}
	return out
}

func TestTUIDreamStatusAndManualReport(t *testing.T) {
	root := t.TempDir()
	prevSpawn := spawnDreamTUI
	defer func() { spawnDreamTUI = prevSpawn }()

	spawned := 0
	var lastDryRun bool
	spawnDreamTUI = func(ctx context.Context, dir string, dryRun bool) (dreamcmd.SubprocessResult, error) {
		spawned++
		lastDryRun = dryRun
		return dreamcmd.SubprocessResult{Report: dream.Report{Merged: 1, Distilled: 2, DryRun: dryRun}}, nil
	}

	m := NewModel(Options{Dream: dream.NewConfig(nil, 7, 20).WithModel("dream-model")})
	m.dreamMemoryRoot = root
	m.cwd = t.TempDir()

	// status renders locally and never spawns a subprocess.
	tm, _ := m.runDreamCommand("/dream status")
	m = tm.(Model)
	shown := stripANSI(m.transcript.renderAll())
	if spawned != 0 || !strings.Contains(shown, "dream:") || !strings.Contains(shown, "dream-model") {
		t.Fatalf("status should render without spawning, spawned=%d\n%s", spawned, shown)
	}

	// dry-run runs the subprocess and renders the DRY-RUN table.
	tm, cmd := m.runDreamCommand("/dream --dry-run")
	m = tm.(Model)
	if !m.running || m.dreamCancel == nil {
		t.Fatal("manual /dream should enter running state with cancel handle")
	}
	var done *dreamDoneMsg
	for _, msg := range runDreamBatch(t, cmd) {
		if d, ok := msg.(dreamDoneMsg); ok {
			done = &d
		}
	}
	if done == nil {
		t.Fatal("no dreamDoneMsg produced")
	}
	tm, _ = m.Update(*done)
	m = tm.(Model)
	shown = stripANSI(m.transcript.renderAll())
	if !lastDryRun || m.running || m.dreamCancel != nil || !strings.Contains(shown, "DRY-RUN") {
		t.Fatalf("after dry-run done: lastDryRun=%v running=%v\n%s", lastDryRun, m.running, shown)
	}
}

func TestTUIDreamEscCancelsSubprocessWithoutFailureText(t *testing.T) {
	prevSpawn := spawnDreamTUI
	defer func() { spawnDreamTUI = prevSpawn }()

	started := make(chan struct{}, 1)
	spawnDreamTUI = func(ctx context.Context, dir string, dryRun bool) (dreamcmd.SubprocessResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		return dreamcmd.SubprocessResult{}, errors.New("signal: killed")
	}

	m := NewModel(Options{})
	m.dreamMemoryRoot = t.TempDir()
	m.cwd = t.TempDir()
	tm, cmd := m.runDreamCommand("/dream")
	m = tm.(Model)

	var doneMsgs []tea.Msg
	// First run the dream subcommand in background after triggering Esc.
	doneCh := make(chan tea.Msg, 4)
	go func() {
		for _, sub := range cmdBatch(cmd) {
			ch := make(chan tea.Msg, 1)
			go func(c tea.Cmd) { ch <- c() }(sub)
			select {
			case got := <-ch:
				doneCh <- got
			case <-time.After(3 * time.Second):
			}
		}
		close(doneCh)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("spawn not started")
	}
	tm, _ = m.handleEsc()
	m = tm.(Model)
	if !strings.Contains(stripANSI(m.transcript.renderAll()), "canceling dream") {
		t.Fatal("Esc did not trigger dream cancel")
	}
	for msg := range doneCh {
		if msg != nil {
			doneMsgs = append(doneMsgs, msg)
		}
	}
	var handled bool
	for _, msg := range doneMsgs {
		if d, ok := msg.(dreamDoneMsg); ok {
			tm, _ = m.Update(d)
			m = tm.(Model)
			handled = true
		}
	}
	if !handled {
		t.Fatal("expected dreamDoneMsg after cancel")
	}
	shown := stripANSI(m.transcript.renderAll())
	if m.running || m.dreamCancel != nil || !strings.Contains(shown, "dream consolidation canceled") || strings.Contains(shown, "dream failed") {
		t.Fatalf("cancelled dream state wrong: running=%v\n%s", m.running, shown)
	}
}

func cmdBatch(cmd tea.Cmd) []tea.Cmd {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if b, ok := msg.(tea.BatchMsg); ok {
		return b
	}
	return []tea.Cmd{func() tea.Msg { return msg }}
}

func TestTUIDreamLockContentionBackgroundGateAndInit(t *testing.T) {
	prevSpawn := spawnDreamTUI
	defer func() { spawnDreamTUI = prevSpawn }()
	spawnDreamTUI = func(ctx context.Context, dir string, dryRun bool) (dreamcmd.SubprocessResult, error) {
		return dreamcmd.SubprocessResult{Report: dream.Report{Deduped: 1}}, nil
	}

	root := t.TempDir()
	lk, err := dream.AcquireLock(root)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Release()

	m := NewModel(Options{})
	// While another task holds m.running, /dream must not spawn or overwrite state.
	mBusy := NewModel(Options{})
	mBusy.dreamMemoryRoot = t.TempDir()
	mBusy.running = true
	tm, _ := mBusy.runDreamCommand("/dream")
	mBusy = tm.(Model)
	if mBusy.dreamCancel != nil || !mBusy.running || !strings.Contains(stripANSI(mBusy.transcript.renderAll()), "another run is in progress") {
		t.Fatal("busy guard failed for concurrent /dream")
	}

	m.dreamMemoryRoot = root
	tm, _ = m.runDreamCommand("/dream")
	m = tm.(Model)
	if m.running || !strings.Contains(stripANSI(m.transcript.renderAll()), "已有 dream 在运行") {
		t.Fatalf("expected lock notice without running, running=%v", m.running)
	}
	// Never-run root is not auto-due (manual first run required).
	m2 := NewModel(Options{Dream: dream.NewConfig(nil, 7, 20)})
	m2.dreamMemoryRoot = t.TempDir()
	if cmd := m2.maybeStartBackgroundDreamCmd(); cmd != nil {
		t.Fatal("never-run root should not auto-trigger background dream")
	}

	// Overdue root triggers background command and reports changes on completion.
	root3 := t.TempDir()
	now := time.Now()
	dreamNow = func() time.Time { return now }
	defer func() { dreamNow = time.Now }()
	if err := dream.SaveState(root3, dream.State{LastRunAt: now.Add(-30 * 24 * time.Hour), LastStatus: "ok", ScheduleStart: now.Add(-30 * 24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	m3 := NewModel(Options{Dream: dream.NewConfig(nil, 7, 20)})
	m3.dreamMemoryRoot = root3
	bgCmd := m3.maybeStartBackgroundDreamCmd()
	if bgCmd == nil {
		t.Fatal("overdue root should produce background dream cmd")
	}
	bgMsg := bgCmd()
	done, ok := bgMsg.(dreamDoneMsg)
	if !ok || !done.background {
		t.Fatalf("expected background dreamDoneMsg, got %T", bgMsg)
	}
	tm, _ = m3.Update(done)
	m3 = tm.(Model)
	if !strings.Contains(stripANSI(m3.transcript.renderAll()), "deduped 1") {
		t.Fatal("background changes summary not added to transcript")
	}
}
