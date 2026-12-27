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
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/pflag"

	"github.com/sparrow-agent/sparrow-agent/internal/cli"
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
		return runList(args, out, errOut)
	default:
		fmt.Fprintf(errOut, "sparrow session: unknown command %q (want export or list)\n", cmd)
		return 2
	}
}

func runList(args []string, out, errOut io.Writer) int {
	flags := pflag.NewFlagSet("session list", pflag.ContinueOnError)
	flags.SetOutput(errOut)
	project := flags.Bool("project", false, "only sessions in the current directory")
	all := flags.Bool("all", false, "show all projects (default)")
	if err := flags.Parse(args); err != nil {
		if err == pflag.ErrHelp {
			return 0
		}
		return 2
	}
	if (*project && *all) || flags.NArg() != 0 {
		fmt.Fprintln(errOut, "usage: sparrow session list [--project|--all]")
		return 2
	}
	store, err := headless.SessionStore()
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	filter := pubsession.ListFilter{IncludeAll: !*project}
	if *project {
		filter.Cwd, err = os.Getwd()
		if err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
	}
	items, err := store.Public().List(filter)
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	if len(items) == 0 {
		fmt.Fprintln(out, "no sessions")
	}
	for _, s := range items {
		fmt.Fprintf(out, "%s\t%s\t%s\t%q\t%q\n", s.ID, s.UpdatedAt.Local().Format("2006-01-02 15:04"), s.Model, s.Title, s.Cwd)
	}
	return 0
}

// Export an arbitrary .jsonl through the normal redaction and atomic-write
// path without importing it into the user's session list or changing its ID.
func archiveStore(path string) (*session.Store, string, func(), error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, "", nil, err
	}
	if !info.Mode().IsRegular() || filepath.Ext(path) != ".jsonl" {
		return nil, "", nil, fmt.Errorf("expected a regular .jsonl transcript")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, "", nil, err
	}
	defer f.Close()
	h, entries, err := pubsession.ReadJSONL(f)
	if err != nil {
		return nil, "", nil, err
	}
	dir, err := os.MkdirTemp("", "sparrow-export-*")
	if err != nil {
		return nil, "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	store, err := session.NewStore(dir)
	if err == nil {
		err = store.Public().WriteTranscript(h, entries)
	}
	if err != nil {
		cleanup()
		return nil, "", nil, err
	}
	return store, h.ID, cleanup, nil
}

// runExport implements `sparrow session export <id> [flags]`.
func runExport(args []string, out, errOut io.Writer) int {
	flags := pflag.NewFlagSet("session export", pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var format, outputPath string
	var noRedact, includeSys, help bool
	flags.StringVarP(&format, "format", "f", "", "output format (md, json, html)")
	flags.StringVarP(&outputPath, "output", "o", "", "output path (default stdout)")
	flags.BoolVar(&noRedact, "no-redact", false, "include unredacted content")
	flags.BoolVar(&includeSys, "include-system-prompt", false, "include the system prompt")
	flags.BoolVarP(&help, "help", "h", false, "show help")
	if err := flags.Parse(args); err != nil {
		fmt.Fprintf(errOut, "sparrow session export: %v\n", err)
		return 2
	}
	const usage = "usage: sparrow session export <session-id|name|path.jsonl> [flags]"
	if help {
		fmt.Fprintln(out, usage)
		fmt.Fprint(out, flags.FlagUsages())
		return 0
	}
	if flags.NArg() != 1 || flags.Arg(0) == "" {
		fmt.Fprintln(errOut, usage)
		return 2
	}
	id := flags.Arg(0)

	store, err := headless.SessionStore()
	if err != nil {
		fmt.Fprintf(errOut, "sparrow session export: %v\n", err)
		return 1
	}

	source := id
	if cli.IsTranscriptPath(id) {
		var cleanup func()
		store, id, cleanup, err = archiveStore(id)
		if err == nil {
			defer cleanup()
		}
	} else {
		var cwd string
		cwd, err = os.Getwd()
		if err == nil {
			id, err = cli.ResolveSavedID(store, cwd, id)
		}
		if err == nil {
			source = filepath.Join(store.Dir(), session.FileName(id))
		}
	}
	if err != nil {
		fmt.Fprintf(errOut, "sparrow session export: %v\n", err)
		return 1
	}
	if dst, err := os.Stat(outputPath); err == nil {
		if src, err := os.Stat(source); err == nil && os.SameFile(src, dst) {
			fmt.Fprintln(errOut, "cannot overwrite the source transcript")
			return 2
		}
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
