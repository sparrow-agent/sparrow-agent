package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
	"github.com/spf13/pflag"
)

const pickerTarget = "\x00pick"

// Keep --resume ID and -r ID compatible with pflag's required-value syntax.
// Only supply a sentinel for a bare option, never after the -- terminator.
func parseSessionFlags(fs *pflag.FlagSet, args []string) error {
	args = append([]string(nil), args...)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if (arg == "--resume" || arg == "-r") && (i+1 == len(args) || strings.HasPrefix(args[i+1], "-")) {
			args[i] += "=" + pickerTarget
			continue
		}
		// Skip other flags' values, which can themselves be literal "--resume".
		if strings.HasPrefix(arg, "--") && !strings.Contains(arg, "=") {
			if f := fs.Lookup(arg[2:]); f != nil && f.NoOptDefVal == "" {
				i++
			}
		} else if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") {
			for j := 1; j < len(arg); j++ {
				f := fs.ShorthandLookup(arg[j : j+1])
				if f == nil {
					break
				}
				if f.NoOptDefVal == "" {
					if j == len(arg)-1 {
						i++
					}
					break
				}
			}
		}
	}
	return fs.ParseAll(args, func(f *pflag.Flag, value string) error {
		switch f.Name {
		case "session-id", "resume", "name", "continue", "fork-session":
			if f.Changed {
				return fmt.Errorf("duplicate --%s", f.Name)
			}
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("empty --%s", f.Name)
			}
		}
		return fs.Set(f.Name, value)
	})
}

func validateSessionFlags(o cliOptions) error {
	resume := o.resumeID != "" || o.continueLast
	switch {
	case o.resumeID != "" && o.continueLast:
		return fmt.Errorf("--resume and --continue are mutually exclusive")
	case o.forkSession && !resume:
		return fmt.Errorf("--fork-session requires --resume or --continue")
	case resume && o.start.ID != "":
		return fmt.Errorf("--session-id requires a fresh session")
	case resume && !o.forkSession && o.start.Name != "":
		return fmt.Errorf("--name requires a new session or --fork-session")
	}
	return o.start.Validate()
}

func pickSession(store *session.Store, cwd string, in io.Reader, out io.Writer) (string, error) {
	items, _, err := cli.ListSessionSummaries(store, cwd, false)
	if err != nil {
		return "", err
	}
	if len(items) == 0 {
		return "", fmt.Errorf("no saved sessions")
	}
	for i, s := range items {
		fmt.Fprintf(out, "%d. %s  %q  %q\n", i+1, s.ID, s.Title, s.Cwd)
	}
	fmt.Fprint(out, "Select a session number: ")
	// Do not buffer away subsequent lines from a piped REPL.
	var line strings.Builder
	var b [1]byte
	for line.Len() < 20 {
		if _, err := io.ReadFull(in, b[:]); err != nil {
			return "", fmt.Errorf("session selection canceled")
		}
		if b[0] == '\n' {
			break
		}
		line.WriteByte(b[0])
	}
	if line.Len() >= 20 {
		return "", fmt.Errorf("invalid session selection")
	}
	n, err := strconv.Atoi(strings.TrimSpace(line.String()))
	if err != nil || n < 1 || n > len(items) {
		return "", fmt.Errorf("invalid session selection")
	}
	return items[n-1].ID, nil
}

func selectSession(store *session.Store, arg string, o cliOptions, in io.Reader, out io.Writer) (string, session.SessionHeader, error) {
	var h session.SessionHeader
	cwd, err := os.Getwd()
	if err != nil {
		return "", h, err
	}
	if o.forkSession && cli.IsTranscriptPath(arg) {
		if !strings.HasSuffix(arg, ".jsonl") {
			return "", h, fmt.Errorf("expected a .jsonl transcript")
		}
		h, err := store.ForkArchive(arg, pubsession.ForkOptions{Title: o.start.Name, Cwd: cwd})
		return h.ID, h, err
	}
	var id string
	if arg == pickerTarget {
		id, err = pickSession(store, cwd, in, out)
	} else {
		id, err = cli.ResolveSavedID(store, cwd, arg)
	}
	if err != nil {
		return "", h, err
	}
	h, _, leaf, err := store.LoadActiveBranch(id, "")
	if err != nil {
		return "", h, err
	}
	if o.forkSession {
		fork, err := store.Public().Fork(id, leaf, pubsession.ForkOptions{Title: o.start.Name, Cwd: cwd})
		if err != nil {
			return "", h, err
		}
		id = fork.ID
		h, _, _, err = store.LoadActiveBranch(id, "")
	}
	return id, h, err
}
