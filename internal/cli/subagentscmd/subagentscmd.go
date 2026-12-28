// Package subagentscmd implements `sparrow subagents`, reading status snapshots
// published by running Sparrow processes for external tooling and scripts.
package subagentscmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/subagentstatus"
)

// Run executes `sparrow subagents [--json] [--pane <pane>] [--session <id>]
// [--all]` and returns a process exit code.
func Run(args []string, out, errOut io.Writer) int {
	var (
		asJSON    bool
		showAll   bool
		pane      string
		sessionID string
	)
	valueAfter := func(i *int, flag string) (string, bool) {
		if strings.HasPrefix(args[*i], flag+"=") {
			v := strings.TrimPrefix(args[*i], flag+"=")
			if v == "" {
				fmt.Fprintf(errOut, "sparrow subagents: %s needs a value\n", flag)
				return "", false
			}
			return v, true
		}
		if *i+1 >= len(args) || strings.TrimSpace(args[*i+1]) == "" {
			fmt.Fprintf(errOut, "sparrow subagents: %s needs a value\n", flag)
			return "", false
		}
		*i++
		return args[*i], true
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--json" || arg == "-j":
			asJSON = true
		case arg == "--all" || arg == "-a":
			showAll = true
		case arg == "--pane" || strings.HasPrefix(arg, "--pane="):
			v, ok := valueAfter(&i, "--pane")
			if !ok {
				return 2
			}
			pane = v
		case arg == "--session" || strings.HasPrefix(arg, "--session="):
			v, ok := valueAfter(&i, "--session")
			if !ok {
				return 2
			}
			sessionID = v
		case arg == "--help" || arg == "-h":
			printUsage(out)
			return 0
		default:
			fmt.Fprintf(errOut, "sparrow subagents: unknown argument %q\n", arg)
			printUsage(errOut)
			return 2
		}
	}
	if !showAll && pane == "" && sessionID == "" {
		pane = strings.TrimSpace(os.Getenv("SPARROW_PANE"))
		if pane == "" {
			pane = strings.TrimSpace(os.Getenv("HYLA_PANE"))
		}
	}

	snaps, err := subagentstatus.LoadDir()
	if err != nil {
		fmt.Fprintf(errOut, "sparrow subagents: %v\n", err)
		return 1
	}
	filtered := make([]subagentstatus.Snapshot, 0, len(snaps))
	for _, snap := range snaps {
		if pane != "" && snap.Pane != pane {
			continue
		}
		if sessionID != "" && snap.Session != sessionID {
			continue
		}
		filtered = append(filtered, snap)
	}

	if asJSON {
		payload := struct {
			Read      int64                     `json:"read"`
			Snapshots []subagentstatus.Snapshot `json:"snapshots"`
		}{
			Read:      time.Now().UnixMilli(),
			Snapshots: filtered,
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(payload); err != nil {
			fmt.Fprintf(errOut, "sparrow subagents: %v\n", err)
			return 1
		}
		return 0
	}
	printSnapshots(out, filtered)
	return 0
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: sparrow subagents [--json] [--pane <pane>] [--session <id>] [--all]")
}

func printSnapshots(out io.Writer, snaps []subagentstatus.Snapshot) {
	total := 0
	for _, snap := range snaps {
		total += len(snap.Subagents)
	}
	if total == 0 {
		fmt.Fprintln(out, "no subagents")
		return
	}
	for _, snap := range snaps {
		if len(snap.Subagents) == 0 {
			continue
		}
		header := fmt.Sprintf("pid %d", snap.PID)
		if snap.Pane != "" {
			header = "pane " + snap.Pane + " · " + header
		}
		if snap.Session != "" {
			header += " · session " + snap.Session
		}
		if snap.Dir != "" {
			header += " · " + snap.Dir
		}
		fmt.Fprintln(out, header)
		for _, s := range snap.Subagents {
			detail := s.Tool
			if detail == "" {
				detail = s.State
			}
			model := ""
			if s.Model != "" {
				model = " [" + s.Model + "]"
			}
			fmt.Fprintf(out, "  %-8s %-10s %s%s  (%s)  (%s)\n",
				s.State, s.Type, s.Task, model, detail, subagentDuration(s))
		}
	}
}

func subagentDuration(s subagentstatus.Subagent) string {
	if s.Start == 0 {
		return "?"
	}
	end := s.End
	if end == 0 {
		end = time.Now().UnixMilli()
	}
	d := time.Duration(end-s.Start) * time.Millisecond
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}
