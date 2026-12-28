// Package workspacecmd implements `sparrow workspace` subcommands for replaying
// saved isolated-workspace patch bundles outside interactive sessions.
package workspacecmd

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/workspace"
)

// Run executes `sparrow workspace apply <bundle.json> [--root <repoDir>]` and
// returns a process exit code (0 applied/empty, 1 conflict or failure, 2 usage).
func Run(args []string, out, errOut io.Writer) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		printUsage(out)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	if args[0] != "apply" {
		fmt.Fprintf(errOut, "sparrow workspace: unknown subcommand %q\n", args[0])
		printUsage(errOut)
		return 2
	}
	rest := args[1:]
	var bundlePath, rootDir string
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case a == "--root" || a == "-C":
			if i+1 >= len(rest) || strings.TrimSpace(rest[i+1]) == "" {
				fmt.Fprintf(errOut, "sparrow workspace apply: %s needs a value\n", a)
				return 2
			}
			i++
			rootDir = rest[i]
		case strings.HasPrefix(a, "--root="):
			rootDir = strings.TrimSpace(strings.TrimPrefix(a, "--root="))
			if rootDir == "" {
				fmt.Fprintln(errOut, "sparrow workspace apply: --root needs a value")
				return 2
			}
		case a == "--help" || a == "-h":
			printUsage(out)
			return 0
		case strings.HasPrefix(a, "-"):
			fmt.Fprintf(errOut, "sparrow workspace apply: unknown flag %q\n", a)
			return 2
		default:
			if bundlePath != "" {
				fmt.Fprintln(errOut, "sparrow workspace apply: expected a single <bundle.json> argument")
				return 2
			}
			bundlePath = a
		}
	}
	if bundlePath == "" {
		fmt.Fprintln(errOut, "sparrow workspace apply: missing <bundle.json>")
		printUsage(errOut)
		return 2
	}
	ps, err := workspace.LoadPatchBundle(bundlePath)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow workspace apply: %v\n", err)
		return 1
	}
	if ps.IsEmpty() {
		fmt.Fprintln(out, "bundle contains no file changes")
		return 0
	}
	if rootDir == "" {
		cwd, gerr := os.Getwd()
		if gerr != nil {
			fmt.Fprintf(errOut, "sparrow workspace apply: resolve cwd: %v\n", gerr)
			return 1
		}
		// Bundle paths are relative to the git repository TOPLEVEL (not a
		// subdirectory cwd), so resolve the toplevel before applying.
		top, terr := gitToplevel(cwd)
		if terr != nil {
			fmt.Fprintf(errOut, "sparrow workspace apply: could not resolve git toplevel from %s (%v); pass --root <repoToplevel> explicitly\n", cwd, terr)
			return 1
		}
		rootDir = top
	}
	rootDir, err = filepath.Abs(rootDir)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow workspace apply: invalid --root: %v\n", err)
		return 2
	}
	rec, err := workspace.ApplyWithJournal(rootDir, ps, defaultJournalDir())
	if err != nil {
		fmt.Fprintf(errOut, "sparrow workspace apply: %v\n", err)
		if rec != nil && !rec.RolledBack {
			fmt.Fprintf(errOut, "incomplete journal recorded at %s (use /workspace recover in an isolated session)\n", defaultJournalDir())
		}
		return 1
	}
	fmt.Fprintf(out, "applied %d file change(s) from %s to %s (patch %s, journal %s)\n", len(ps.Changes), bundlePath, rootDir, rec.PatchDigest, rec.ID)
	return 0
}

func gitToplevel(dir string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	top := strings.TrimSpace(string(out))
	if top == "" {
		return "", fmt.Errorf("empty git toplevel output")
	}
	return top, nil
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: sparrow workspace apply <bundle.json> [--root <repoDir>]  (defaults --root to git rev-parse --show-toplevel)")
	fmt.Fprintln(w, "  Replay a saved worktree patch bundle (saved on exit in $SPARROW_HOME/workspace-patches)")
	fmt.Fprintln(w, "  with conflict preflight and journaled rollback; never overwrites conflicting files.")
}

func defaultJournalDir() string {
	if dir := strings.TrimSpace(os.Getenv("SPARROW_HOME")); dir != "" {
		return filepath.Join(dir, "workspace-journal")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".sparrow", "workspace-journal")
}
