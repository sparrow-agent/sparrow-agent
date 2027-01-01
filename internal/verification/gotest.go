package verification

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/procgroup"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

type goTestEvent struct {
	Time    time.Time `json:"Time"`
	Action  string    `json:"Action"`
	Package string    `json:"Package"`
	Test    string    `json:"Test"`
	Elapsed float64   `json:"Elapsed"`
	Output  string    `json:"Output"`
}

// GoTestVerifier runs `go test -json -count=1` (plus optional `-race`) and parses
// structured test events so cache hits, zero-match patterns, skips, build
// failures, and timeouts are classified accurately.
type GoTestVerifier struct {
	Race bool
}

// Kind implements Verifier.
func (v GoTestVerifier) Kind() string {
	if v.Race {
		return "race"
	}
	return "go_test"
}

// Run implements Verifier. Commands run in their own process group so timeout or
// cancellation kills spawned test binaries as well as the go tool.
func (v GoTestVerifier) Run(ctx context.Context, req VerifyRequest) ([]Evidence, error) {
	args := []string{"test", "-json", "-count=1"}
	if v.Race {
		args = append(args, "-race")
	}
	if req.Criterion.RunPattern != "" {
		args = append(args, "-run", req.Criterion.RunPattern)
	}
	if len(req.Criterion.Args) > 0 {
		args = append(args, req.Criterion.Args...)
	} else {
		args = append(args, "./...")
	}

	started := time.Now().UTC()
	cmd := exec.CommandContext(ctx, "go", args...)
	procgroup.Configure(cmd)
	cmd.Dir = req.WorkingDir
	// Scrub credential-shaped vars and SPARROW_* internals so test binaries
	// cannot leak ambient secrets into failure summaries/session logs; explicit
	// req.Env entries are appended last.
	cmd.Env = append(provider.ScrubEnv(os.Environ(), nil), req.Env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	finished := time.Now().UTC()

	exitCode := 0
	if runErr != nil {
		exitCode = -1
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			exitCode = ee.ExitCode()
		}
	}

	raw := append([]byte(nil), stdout.Bytes()...)
	if stderr.Len() > 0 {
		raw = append(raw, '\n')
		raw = append(raw, stderr.Bytes()...)
	}
	artDig, artPath := WriteArtifact(req.ArtifactDir, v.Kind()+"-"+req.Criterion.ID, raw)

	ledger, status, summary := parseGoTestJSON(stdout.Bytes(), stderr.String(), req.Criterion.Expected, runErr, ctx.Err())

	ev := Evidence{
		BaseSnapshotID:      req.BaseSnapshotID,
		CandidateSnapshotID: req.CandidateSnapshotID,
		PatchDigest:         req.PatchDigest,
		ValidationPlanID:    req.ValidationPlanID,
		CriterionID:         req.Criterion.ID,
		Provenance:          ProvenanceRuntimeObserved,
		Status:              status,
		Executor:            v.Kind(),
		Argv:                append([]string{"go"}, args...),
		WorkingDir:          req.WorkingDir,
		EnvironmentDigest:   EnvironmentDigest(cmd.Env),
		ToolchainVersion:    runtime.Version(),
		ExitCode:            exitCode,
		StartedAt:           started,
		FinishedAt:          finished,
		ArtifactDigest:      artDig,
		ArtifactPath:        artPath,
		Scope:               strings.Join(args[1:], " "),
		Summary:             summary,
		Ledger:              ledger,
	}
	return []Evidence{ev}, nil
}

func parseGoTestJSON(stdout []byte, stderr string, expected []string, runErr, ctxErr error) (*TestLedger, Status, string) {
	ledger := &TestLedger{ExpectedTests: append([]string(nil), expected...)}
	passed := map[string]bool{}
	failed := map[string]bool{}
	skipped := map[string]bool{}
	executed := map[string]bool{}
	buildFailed := false
	noTests := false
	noTestsToRun := false
	parsedEvents := 0
	var failureLines []string
	var buildLines []string

	addDetail := func(list *[]string, line string, max int) {
		line = strings.TrimSpace(line)
		if line == "" || len(*list) >= max {
			return
		}
		if len(line) > 180 {
			line = line[:180] + "…"
		}
		for _, prev := range *list {
			if prev == line {
				return
			}
		}
		*list = append(*list, line)
	}

	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if line[0] != '{' {
			addDetail(&buildLines, string(line), 6)
			continue
		}
		var ev goTestEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		parsedEvents++
		if strings.Contains(ev.Output, "WARNING: DATA RACE") || strings.Contains(ev.Output, "race detected during execution of test") {
			ledger.RaceDetected = true
		}
		if ev.Test == "" {
			if ev.Action == "fail" || strings.Contains(ev.Output, "[build failed]") {
				if strings.Contains(ev.Output, "[build failed]") {
					buildFailed = true
				}
			}
			if strings.Contains(ev.Output, "[no test files]") {
				noTests = true
			}
			if strings.Contains(ev.Output, "no tests to run") {
				noTestsToRun = true
			}
			if strings.Contains(ev.Output, ".go:") {
				addDetail(&buildLines, ev.Output, 6)
			}
			continue
		}
		key := ev.Package + "." + ev.Test
		switch ev.Action {
		case "output":
			// Tests can opt into stable observations without comparing timing, paths
			// or unrelated diagnostic logs. Preserve order for repeated side effects.
			if _, value, ok := strings.Cut(ev.Output, "SPARROW_OBSERVE "); ok {
				if ledger.Observations == nil {
					ledger.Observations = make(map[string][]string)
				}
				ledger.Observations[key] = append(ledger.Observations[key], strings.TrimSpace(value))
			}
		case "run":
			executed[key] = true
		case "pass":
			executed[key] = true
			passed[key] = true
		case "fail":
			executed[key] = true
			failed[key] = true
		case "skip":
			executed[key] = true
			skipped[key] = true
		}
		if ev.Action == "output" && strings.Contains(ev.Output, "_test.go:") {
			addDetail(&failureLines, ev.Output, 6)
		}
	}

	for _, ln := range strings.Split(stderr, "\n") {
		if strings.Contains(ln, "[build failed]") || strings.Contains(ln, "cannot find") || strings.Contains(ln, ".go:") {
			buildFailed = true
			addDetail(&buildLines, ln, 6)
		}
	}

	ledger.BuildFailed = buildFailed
	ledger.RaceDetected = ledger.RaceDetected || strings.Contains(stderr, "WARNING: DATA RACE")
	ledger.ExecutedTests = sortedKeys(executed)
	ledger.PassedTests = sortedKeys(passed)
	ledger.FailedTests = sortedKeys(failed)
	ledger.SkippedTests = sortedKeys(skipped)

	for _, want := range expected {
		found := false
		for execName := range executed {
			if execName == want || strings.HasSuffix(execName, "."+want) {
				found = true
				break
			}
		}
		if !found {
			ledger.MissingTests = append(ledger.MissingTests, want)
		}
	}
	sort.Strings(ledger.MissingTests)

	clip := func(s string) string {
		if len(s) > 900 {
			return s[:900] + "…"
		}
		return s
	}

	switch {
	case ctxErr != nil:
		return ledger, StatusCancelled, clip(fmt.Sprintf("cancelled/timeout: %v", ctxErr))
	case scanner.Err() != nil:
		return ledger, StatusInfrastructureError, clip("incomplete test event stream: " + scanner.Err().Error())
	case buildFailed:
		return ledger, StatusFailed, clip("package build failed: " + strings.Join(buildLines, " | "))
	case len(failed) > 0:
		return ledger, StatusFailed, clip(fmt.Sprintf("%d passed, %d failed, %d skipped; failed: %s; %s",
			len(passed), len(failed), len(skipped), strings.Join(shortNames(ledger.FailedTests, 5), ", "), strings.Join(failureLines, " | ")))
	case runErr != nil && parsedEvents == 0:
		return ledger, StatusInfrastructureError, clip(fmt.Sprintf("go test failed before emitting events: %v; %s", runErr, strings.Join(buildLines, " | ")))
	case runErr != nil:
		return ledger, StatusFailed, clip(fmt.Sprintf("go test exited non-zero: %v; %s", runErr, strings.Join(buildLines, " | ")))
	case len(ledger.MissingTests) > 0:
		return ledger, StatusInconclusive, clip(fmt.Sprintf("missing %d expected test(s): %s", len(ledger.MissingTests), strings.Join(ledger.MissingTests, ", ")))
	case len(executed) == 0 && (noTests || noTestsToRun || len(passed) == 0):
		return ledger, StatusInconclusive, "zero tests executed (no test files or zero matches)"
	case len(passed) == 0 && len(skipped) > 0:
		return ledger, StatusSkipped, fmt.Sprintf("all %d executed test(s) were skipped", len(skipped))
	default:
		return ledger, StatusPassed, fmt.Sprintf("%d passed, %d skipped (uncached -count=1)", len(passed), len(skipped))
	}
}

func shortNames(names []string, max int) []string {
	out := append([]string(nil), names...)
	for i, n := range out {
		if idx := strings.LastIndexByte(n, '.'); idx >= 0 {
			out[i] = n[idx+1:]
		}
	}
	if len(out) > max {
		out = out[:max]
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
