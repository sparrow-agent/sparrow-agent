// Package sessioncmd implements the `sparrow session` subcommand family
// (issue #570): sharing persisted sessions from the command line, without
// entering the REPL. It dispatches early in cmd/sparrow, the same way the
// package-management subcommands do.
//
//	sparrow session export <id> [--format md|json|html] [--output path]
//	                         [--no-redact] [--include-system-prompt]
//
// The Markdown format is the shareable default: credential-shaped strings are
// redacted (default on) and the system prompt is dropped (opt-in with
// --include-system-prompt). JSONL stays the lossless resumable archive and
// rejects redaction; HTML is the self-contained transcript. Upload or
// publication of the produced file (e.g. to a dataset host) is deliberately
// out of scope — pipe the file to the tool of your choice.
package sessioncmd

import (
	"fmt"
	"io"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/cli/headless"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

// Run executes a session subcommand (cmd) with arguments (args), writing
// output to out and errors to errOut. It returns a process exit code.
func Run(cmd string, args []string, out, errOut io.Writer) int {
	switch cmd {
	case "export":
		return runExport(args, out, errOut)
	case "list":
		return runList(out, errOut)
	default:
		fmt.Fprintf(errOut, "sparrow session: unknown command %q (want export or list)\n", cmd)
		return 2
	}
}

// runList mirrors sparrow --list-sessions under the session subcommand.
func runList(out, errOut io.Writer) int {
	if err := headless.PrintSessions(out); err != nil {
		fmt.Fprintf(errOut, "sparrow session list: %v\n", err)
		return 1
	}
	return 0
}

// runExport implements `sparrow session export <id> [flags]`. Flags are parsed
// by hand (the top-level pflag set is not engaged for early-dispatch
// subcommands): --format, --output, --no-redact, --include-system-prompt.
func runExport(args []string, out, errOut io.Writer) int {
	var id, format, outputPath string
	noRedact := false
	includeSys := false
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--format", "-f":
			if i+1 >= len(args) {
				fmt.Fprintln(errOut, "sparrow session export: --format needs a value (md, json, html)")
				return 2
			}
			i++
			format = args[i]
		case "--output", "-o":
			if i+1 >= len(args) {
				fmt.Fprintln(errOut, "sparrow session export: --output needs a path")
				return 2
			}
			i++
			outputPath = args[i]
		case "--no-redact":
			noRedact = true
		case "--include-system-prompt":
			includeSys = true
		default:
			if strings.HasPrefix(args[i], "-") {
				fmt.Fprintf(errOut, "sparrow session export: unknown flag %q\n", args[i])
				return 2
			}
			rest = append(rest, args[i])
		}
	}
	if len(rest) != 1 || rest[0] == "" {
		fmt.Fprintln(errOut, "usage: sparrow session export <session-id> [--format md|json|html] [--output path] [--no-redact] [--include-system-prompt]")
		return 2
	}
	id = rest[0]

	store, err := headless.SessionStore()
	if err != nil {
		fmt.Fprintf(errOut, "sparrow session export: %v\n", err)
		return 1
	}

	opts := session.ShareOptions{Redact: !noRedact, IncludeSystemPrompt: includeSys}
	// No explicit --output: stream the document to stdout so the command
	// composes in pipelines (sparrow session export <id> | less).
	if outputPath == "" {
		if format == "" {
			format = "md"
		}
		pubFmt, err := resolveStdoutExportFormat(format, opts.Redact)
		if err != nil {
			fmt.Fprintf(errOut, "sparrow session export: %v\n", err)
			return 2
		}
		if err := store.Public().Export(id, out, pubsession.ExportOptions{
			Format:              pubFmt,
			Redact:              opts.Redact,
			IncludeSystemPrompt: opts.IncludeSystemPrompt,
		}); err != nil {
			fmt.Fprintf(errOut, "sparrow session export: %v\n", err)
			return 1
		}
		return 0
	}

	if format == "" {
		format = session.ExportFormatFromPath(outputPath)
	}
	n, err := store.ExportShare(id, outputPath, format, opts)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow session export: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "exported %d entries to %s (redaction: %v)\n", n, outputPath, !noRedact)
	return 0
}

func resolveStdoutExportFormat(format string, redact bool) (pubsession.ExportFormat, error) {
	switch strings.ToLower(strings.TrimPrefix(format, ".")) {
	case "json", "jsonl":
		if redact {
			return "", fmt.Errorf("redaction does not apply to the lossless JSONL export; use --no-redact or the md format")
		}
		return pubsession.FormatJSONL, nil
	case "html", "htm":
		return pubsession.FormatHTML, nil
	case "", "md", "markdown":
		return pubsession.FormatMarkdown, nil
	default:
		return "", fmt.Errorf("unknown export format %q (want md, json, or html)", format)
	}
}
