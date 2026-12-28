// This file implements the manual `/dream` REPL command (SPEC §4.1, US-007):
// `/dream status` renders the shared status block, while bare `/dream` and
// `/dream --dry-run` spawn the process-isolated consolidation subprocess via
// internal/cli/dreamcmd and render its Report. Argument parsing, lock probing,
// and report renderers are shared with TUI and /memory in dreamcmd.
package repl

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/cli/dreamcmd"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
	"github.com/sparrow-agent/sparrow-agent/internal/dream"
)

// dreamSubprocessResult is the parsed outcome of one spawn: the decoded Report
// plus whatever the child wrote to stderr (surfaced in error messages so a
// failing run is diagnosable).
type dreamSubprocessResult struct {
	report dream.Report
	stderr string
}

// spawnDream is the seam that launches the dream subprocess and decodes its
// stdout Report. Tests substitute a canned result to avoid a real LLM-backed run.
var spawnDream = spawnDreamSubprocess

func spawnDreamSubprocess(ctx context.Context, projectDir string, dryRun bool, parent *dreamcmd.ParentModel) (dreamSubprocessResult, error) {
	res, err := dreamcmd.SpawnSubprocess(ctx, projectDir, dryRun, parent)
	return dreamSubprocessResult{report: res.Report, stderr: res.Stderr}, err
}

// runDream handles an intercepted `/dream` (`status` or `--dry-run`) line.
func runDream(out io.Writer, deps replDeps, line string) {
	root := deps.memoryRoot
	if root == "" {
		root = dream.ResolveMemoryRoot()
	}
	if dreamcmd.IsStatusCommand(line) {
		dreamcmd.RenderStatus(out, root, dreamcmd.NormalizeConfig(deps.dreamCfg), time.Now())
		return
	}
	dryRun := dreamHasDryRun(line)

	progress := "Dreaming… (consolidating memory)"
	if dryRun {
		progress = "Dreaming… (dry-run, analyzing memory — nothing will be written)"
	}
	fmt.Fprintln(out, ui.Colorize(ui.Enabled(), ui.Dim, progress))

	ctx, cancel := context.WithTimeout(context.Background(), dreamRunTimeout)
	defer cancel()
	parent := dreamcmd.NewParentModel(ctx, deps.live, deps.creds)
	res, err := spawnDream(ctx, deps.cwd, dryRun, parent)
	if err != nil {
		fmt.Fprintf(out, "%s %v\n", ui.Colorize(ui.Enabled(), ui.Red, "dream failed:"), err)
		return
	}
	if res.report.Locked {
		fmt.Fprintln(out, ui.Colorize(ui.Enabled(), ui.Yellow, "已有 dream 在运行 (a dream consolidation is already running)"))
		return
	}

	dreamcmd.RenderReportTable(out, res.report)
}

// dreamRunTimeout bounds a manual /dream subprocess (SPEC §6.3 default 10min).
var dreamRunTimeout = 10 * time.Minute

func dreamHasDryRun(line string) bool {
	return dreamcmd.HasDryRun(line)
}

// RenderReportTable writes the full change report table via dreamcmd.
func RenderReportTable(out io.Writer, r dream.Report) {
	dreamcmd.RenderReportTable(out, r)
}

// RenderReportLine renders a compact one-line summary of a dream Report via dreamcmd.
func RenderReportLine(r dream.Report) string {
	return dreamcmd.RenderReportLine(r)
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
