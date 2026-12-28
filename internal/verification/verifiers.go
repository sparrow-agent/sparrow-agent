package verification

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/procgroup"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// BuildVerifier compiles target Go packages one by one with
// `go build -o <tempFile> <pkg>` and removes each temporary output immediately,
// so verification never writes executables or archives into the repository.
// Package patterns (e.g. "./...") are expanded with `go list` filtering to
// packages that have non-test Go files.
type BuildVerifier struct{}

func (BuildVerifier) Kind() string { return "build" }

func (v BuildVerifier) Run(ctx context.Context, req VerifyRequest) ([]Evidence, error) {
	started := time.Now().UTC()
	baseEnv := append(provider.ScrubEnv(os.Environ(), nil), req.Env...)

	targets := req.Criterion.Args
	if len(targets) == 0 {
		targets = []string{"./..."}
	}

	finished := func() time.Time { return time.Now().UTC() }

	// Expand package arguments to concrete import paths with non-test Go files.
	// `go list` type-checks imports only for load; package syntax/type errors do
	// not fail plain `go list` of the pattern itself (compilation runs below).
	listArgs := append([]string{"list", "-f", "{{if .GoFiles}}{{.ImportPath}}{{end}}"}, targets...)
	listCmd := exec.CommandContext(ctx, "go", listArgs...)
	procgroup.Configure(listCmd)
	listCmd.Dir = req.WorkingDir
	listCmd.Env = baseEnv
	var listOut, listErr bytes.Buffer
	listCmd.Stdout = &listOut
	listCmd.Stderr = &listErr
	listRunErr := listCmd.Run()

	var pkgs []string
	seen := map[string]bool{}
	for _, line := range strings.Split(listOut.String(), "\n") {
		p := strings.TrimSpace(line)
		if p != "" && !seen[p] {
			seen[p] = true
			pkgs = append(pkgs, p)
		}
	}

	rawLog := new(bytes.Buffer)
	var (
		status    Status
		summary   string
		exitCode  int
		scopeArgs = strings.Join(targets, " ")
	)

	switch {
	case listRunErr != nil:
		exitCode = 1
		var ee *exec.ExitError
		if !errors.As(listRunErr, &ee) {
			status = StatusInfrastructureError
		} else {
			status = StatusFailed
		}
		summary = compactOutput(listErr.String())
		if summary == "(no output)" {
			summary = listRunErr.Error()
		}
	case ctx.Err() != nil:
		status = StatusCancelled
		summary = fmt.Sprintf("cancelled/timeout: %v", ctx.Err())
	case len(pkgs) == 0:
		status = StatusPassed
		summary = "no non-test Go packages matched target"
	default:
		outDir, err := os.MkdirTemp("", "sparrow-build-out-")
		if err != nil {
			status = StatusInfrastructureError
			summary = fmt.Sprintf("create temp build output dir: %v", err)
			break
		}
		defer os.RemoveAll(outDir)
		outFile := filepath.Join(outDir, "out")

		var failSummaries []string
		status = StatusPassed
		for _, pkg := range pkgs {
			if ctx.Err() != nil {
				status = StatusCancelled
				summary = fmt.Sprintf("cancelled/timeout: %v", ctx.Err())
				break
			}
			args := []string{"build", "-o", outFile, pkg}
			cmd := exec.CommandContext(ctx, "go", args...)
			procgroup.Configure(cmd)
			cmd.Dir = req.WorkingDir
			cmd.Env = baseEnv
			var out bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &out
			runErr := cmd.Run()
			_ = os.Remove(outFile)
			fmt.Fprintf(rawLog, "== go build %s ==\n%s\n", pkg, out.String())

			if runErr != nil {
				ee := &exec.ExitError{}
				if !errors.As(runErr, &ee) {
					if status != StatusFailed {
						status = StatusInfrastructureError
					}
					failSummaries = append(failSummaries, fmt.Sprintf("%s: could not run go build: %v", pkg, runErr))
				} else {
					status = StatusFailed
					if exitCode == 0 {
						exitCode = ee.ExitCode()
					}
					failSummaries = append(failSummaries, fmt.Sprintf("%s: %s", pkg, compactOutput(out.String())))
				}
			}
		}
		if status == StatusPassed {
			summary = fmt.Sprintf("go build passed for %d package(s) (outputs discarded)", len(pkgs))
		} else if summary == "" {
			summary = strings.Join(failSummaries, " | ")
			if len(summary) > 900 {
				summary = summary[:900] + "…"
			}
		}
	}

	artDig, artPath := WriteArtifact(req.ArtifactDir, v.Kind()+"-"+req.Criterion.ID, rawLog.Bytes())
	ev := Evidence{
		BaseSnapshotID:      req.BaseSnapshotID,
		CandidateSnapshotID: req.CandidateSnapshotID,
		PatchDigest:         req.PatchDigest,
		ValidationPlanID:    req.ValidationPlanID,
		CriterionID:         req.Criterion.ID,
		Provenance:          ProvenanceRuntimeObserved,
		Status:              status,
		Executor:            v.Kind(),
		Argv:                append([]string{"go", "build"}, targets...),
		WorkingDir:          req.WorkingDir,
		EnvironmentDigest:   EnvironmentDigest(baseEnv),
		ToolchainVersion:    runtime.Version(),
		ExitCode:            exitCode,
		StartedAt:           started,
		FinishedAt:          finished(),
		ArtifactDigest:      artDig,
		ArtifactPath:        artPath,
		Scope:               scopeArgs,
		Summary:             summary,
	}
	return []Evidence{ev}, nil
}

func compactOutput(raw string) string {
	fields := strings.Fields(raw)
	s := strings.Join(fields, " ")
	if len(s) > 600 {
		return s[:600] + "…"
	}
	if s == "" {
		return "(no output)"
	}
	return s
}

// BeforeAfterResult captures paired regression evidence run against both the
// original baseline and the candidate workspace.
type BeforeAfterResult struct {
	Before         Evidence `json:"before"`
	After          Evidence `json:"after"`
	Reproduced     bool     `json:"reproduced"`
	Fixed          bool     `json:"fixed"`
	Inconclusive   bool     `json:"inconclusive"`
	Interpretation string   `json:"interpretation"`
}

// RunBeforeAfter executes the same Verifier against baselineDir and
// candidateDir. If the baseline did not fail, the regression claim is marked
// Inconclusive rather than passed.
func RunBeforeAfter(ctx context.Context, v Verifier, baseReq, candReq VerifyRequest) (BeforeAfterResult, error) {
	beforeEvs, err := v.Run(ctx, baseReq)
	if err != nil {
		return BeforeAfterResult{}, err
	}
	afterEvs, err := v.Run(ctx, candReq)
	if err != nil {
		return BeforeAfterResult{}, err
	}
	res := BeforeAfterResult{
		Before: beforeEvs[0],
		After:  afterEvs[0],
	}
	res.Reproduced = res.Before.Status == StatusFailed
	res.Fixed = res.Reproduced && res.After.Status == StatusPassed
	if !res.Reproduced {
		res.Inconclusive = true
		res.Interpretation = "baseline did not reproduce failure; regression claim is inconclusive"
	} else if res.Fixed {
		res.Interpretation = "failure reproduced on baseline and passed on candidate"
	} else {
		res.Interpretation = "failure reproduced on baseline but candidate did not pass"
	}
	return res, nil
}
