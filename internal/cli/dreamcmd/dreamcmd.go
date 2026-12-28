// Package dreamcmd provides shared subprocess execution, lock inspection,
// argument parsing, and report/status rendering for /dream across REPL, TUI,
// and /memory.
package dreamcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
	"github.com/sparrow-agent/sparrow-agent/internal/dream"
)

// RunTimeout bounds a manual or background /dream subprocess.
var RunTimeout = 10 * time.Minute

// SubprocessResult is the parsed outcome of one `sparrow --dream` invocation.
type SubprocessResult struct {
	Report dream.Report
	Stderr string
}

// SpawnSubprocess runs `sparrow --dream [--dream-dry-run] -C <projectDir>` to
// completion, capturing stdout (single-line Report JSON) and stderr.
func SpawnSubprocess(ctx context.Context, projectDir string, dryRun bool) (SubprocessResult, error) {
	exe, err := os.Executable()
	if err != nil {
		return SubprocessResult{}, fmt.Errorf("resolve sparrow executable: %w", err)
	}
	args := []string{"--dream"}
	if dryRun {
		args = append(args, "--dream-dry-run")
	}
	if projectDir != "" {
		args = append(args, "-C", projectDir)
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	errTail := strings.TrimSpace(stderr.String())
	if runErr != nil {
		if errTail != "" {
			return SubprocessResult{Stderr: errTail}, fmt.Errorf("%w: %s", runErr, errTail)
		}
		return SubprocessResult{}, runErr
	}
	var report dream.Report
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &report); err != nil {
		return SubprocessResult{Stderr: errTail}, fmt.Errorf("parse report: %w", err)
	}
	return SubprocessResult{Report: report, Stderr: errTail}, nil
}

// IsStatusCommand reports whether line invokes `/dream status`.
func IsStatusCommand(line string) bool {
	arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "/dream"))
	return strings.EqualFold(arg, "status")
}

// HasDryRun reports whether line carries the standalone --dry-run flag.
func HasDryRun(line string) bool {
	for _, f := range strings.Fields(line) {
		if f == "--dry-run" {
			return true
		}
	}
	return false
}

// ReportHasChanges reports whether r reflects any actual mutation.
func ReportHasChanges(r dream.Report) bool {
	return r.Merged > 0 || r.Deduped > 0 || r.PathsCleaned > 0 ||
		r.Pruned > 0 || r.Distilled > 0 ||
		r.Reconciled.Indexed > 0 || r.Reconciled.Pruned > 0
}

// LockHeld reports whether a live dream file lock is currently held. It probes
// the flock without writing anything to the lock file and without creating a
// lock file (or directory) when none exists.
func LockHeld(memoryRoot string) bool {
	if memoryRoot == "" {
		return false
	}
	path := filepath.Join(memoryRoot, "global", "dream", "dream.lock")
	if _, err := os.Stat(path); err != nil {
		return false
	}
	f := flock.New(path)
	ok, err := f.TryLock()
	if err != nil {
		return false
	}
	if ok {
		_ = f.Unlock()
		return false
	}
	return true
}

// NormalizeConfig fills zero-valued IntervalDays / RecentSessions when a caller
// passes a zero-value dream.Config.
func NormalizeConfig(cfg dream.Config) dream.Config {
	if cfg.IntervalDays == 0 && cfg.RecentSessions == 0 && !cfg.Enabled && cfg.Model == "" {
		return dream.NewConfig(nil, 0, 0)
	}
	if cfg.IntervalDays <= 0 {
		cfg.IntervalDays = dream.DefaultIntervalDays
	}
	if cfg.RecentSessions <= 0 {
		cfg.RecentSessions = dream.DefaultRecentSessions
	}
	return cfg
}

// RenderStatus prints a colored status summary of /dream configuration, lock
// state, last run time/status, next due time, and the last report summary/notes.
func RenderStatus(out io.Writer, memoryRoot string, cfg dream.Config, now time.Time) {
	color := ui.Enabled()
	cfg = NormalizeConfig(cfg)
	if now.IsZero() {
		now = time.Now()
	}

	var st dream.State
	if memoryRoot != "" {
		st, _ = dream.LoadState(memoryRoot)
	}
	locked := LockHeld(memoryRoot)

	fmt.Fprintf(out, "%s\n", ui.Colorize(color, ui.Bold, "dream:"))
	if cfg.Enabled {
		fmt.Fprintf(out, "  %s %s\n",
			ui.Colorize(color, ui.Dim, "auto-trigger:"),
			ui.Colorize(color, ui.Green, fmt.Sprintf("enabled (every %d days, recent_sessions=%d)", cfg.IntervalDays, cfg.RecentSessions)))
	} else {
		fmt.Fprintf(out, "  %s %s\n",
			ui.Colorize(color, ui.Dim, "auto-trigger:"),
			ui.Colorize(color, ui.Yellow, "disabled"))
	}

	modelLabel := "inherit (main session)"
	if m := strings.TrimSpace(cfg.Model); m != "" {
		modelLabel = m
	}
	fmt.Fprintf(out, "  %s %s\n", ui.Colorize(color, ui.Dim, "model:"), modelLabel)

	if locked {
		fmt.Fprintf(out, "  %s %s\n",
			ui.Colorize(color, ui.Dim, "running:"),
			ui.Colorize(color, ui.Yellow, "yes (lock held)"))
	} else {
		fmt.Fprintf(out, "  %s %s\n", ui.Colorize(color, ui.Dim, "running:"), "no")
	}

	if st.LastRunAt.IsZero() {
		fmt.Fprintf(out, "  %s %s\n",
			ui.Colorize(color, ui.Dim, "last run:"),
			ui.Colorize(color, ui.Dim, "never (run /dream manually to initialize)"))
	} else {
		status := st.LastStatus
		if status == "" {
			status = "unknown"
		}
		fmt.Fprintf(out, "  %s %s (%s)\n",
			ui.Colorize(color, ui.Dim, "last run:"),
			st.LastRunAt.Format("2006-01-02 15:04:05 MST"),
			status)
	}
	if !st.LastFailure.IsZero() {
		fmt.Fprintf(out, "  %s %s\n",
			ui.Colorize(color, ui.Dim, "last failure:"),
			ui.Colorize(color, ui.Yellow, st.LastFailure.Format("2006-01-02 15:04:05 MST")))
	}

	fmt.Fprintf(out, "  %s %s\n",
		ui.Colorize(color, ui.Dim, "next due:"),
		formatNextDue(cfg, st, now))

	if st.LastReport != nil {
		fmt.Fprintf(out, "  %s %s\n",
			ui.Colorize(color, ui.Dim, "last report:"),
			RenderReportLine(*st.LastReport))
		for _, note := range st.LastReport.Notes {
			fmt.Fprintf(out, "    - %s\n", note)
		}
	}
}

func formatNextDue(cfg dream.Config, st dream.State, now time.Time) string {
	if !cfg.Enabled {
		return "disabled"
	}
	if st.Due(cfg, now) {
		return "due now"
	}
	var dueAt time.Time
	if !st.LastRunAt.IsZero() {
		dueAt = st.LastRunAt.Add(time.Duration(cfg.IntervalDays) * 24 * time.Hour)
	}
	if !st.LastFailure.IsZero() && !dueAt.IsZero() {
		cooldownUntil := st.LastFailure.Add(time.Hour)
		if cooldownUntil.After(dueAt) && cooldownUntil.After(now) {
			rem := cooldownUntil.Sub(now)
			mins := int((rem + time.Minute - 1) / time.Minute)
			return fmt.Sprintf("in %dm (failure cooldown)", mins)
		}
	}
	if dueAt.IsZero() {
		return "manual first run required"
	}
	rem := dueAt.Sub(now)
	date := dueAt.UTC().Format("2006-01-02")
	switch {
	case rem >= 24*time.Hour:
		days := int(rem / (24 * time.Hour))
		hours := int((rem % (24 * time.Hour)) / time.Hour)
		return fmt.Sprintf("in %dd %dh (%s)", days, hours, date)
	case rem >= time.Hour:
		return fmt.Sprintf("in %dh (%s)", int(rem/time.Hour), date)
	default:
		return "<1h"
	}
}

// RenderReportTable writes the full change report table.
func RenderReportTable(out io.Writer, r dream.Report) {
	enabled := ui.Enabled()
	if r.DryRun {
		fmt.Fprintln(out, ui.Colorize(enabled, ui.Bold, "dream report [DRY-RUN — nothing written]"))
	} else {
		fmt.Fprintln(out, ui.Colorize(enabled, ui.Bold, "dream report"))
	}
	rows := []struct {
		label string
		value string
	}{
		{"merged", fmt.Sprintf("%d", r.Merged)},
		{"deduped", fmt.Sprintf("%d", r.Deduped)},
		{"paths-cleaned", fmt.Sprintf("%d", r.PathsCleaned)},
		{"pruned", fmt.Sprintf("%d", r.Pruned)},
		{"distilled", fmt.Sprintf("%d", r.Distilled)},
		{"bytes", fmt.Sprintf("%s → %s", formatBytes(r.BytesBefore), formatBytes(r.BytesAfter))},
		{"files", fmt.Sprintf("%d → %d", r.FilesBefore, r.FilesAfter)},
		{"reconciled", fmt.Sprintf("indexed %d, pruned %d", r.Reconciled.Indexed, r.Reconciled.Pruned)},
	}
	width := 0
	for _, row := range rows {
		if len(row.label) > width {
			width = len(row.label)
		}
	}
	for _, row := range rows {
		label := ui.Colorize(enabled, ui.Dim, fmt.Sprintf("  %-*s", width, row.label))
		fmt.Fprintf(out, "%s  %s\n", label, row.value)
	}
	if len(r.Notes) > 0 {
		fmt.Fprintln(out, ui.Colorize(enabled, ui.Dim, "  notes:"))
		for _, n := range r.Notes {
			fmt.Fprintf(out, "    - %s\n", n)
		}
	}
}

// RenderReportLine renders a compact one-line summary of a dream Report.
func RenderReportLine(r dream.Report) string {
	prefix := "dream:"
	if r.DryRun {
		prefix = "dream [DRY-RUN]:"
	}
	return fmt.Sprintf("%s merged %d, deduped %d, paths-cleaned %d, pruned %d, distilled %d, %s→%s, %d→%d files",
		prefix, r.Merged, r.Deduped, r.PathsCleaned, r.Pruned, r.Distilled,
		formatBytes(r.BytesBefore), formatBytes(r.BytesAfter), r.FilesBefore, r.FilesAfter)
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%cB", float64(n)/float64(div), "KMGT"[exp])
}
