package verification

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/procgroup"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// BuildVerifier runs `go build -o os.DevNull` on target packages (default
// "./...") so compilation is verified without ever writing binaries into the
// repository (for both main and non-main packages).
type BuildVerifier struct{}

func (BuildVerifier) Kind() string { return "build" }

func (v BuildVerifier) Run(ctx context.Context, req VerifyRequest) ([]Evidence, error) {
	// cmd/go special-cases base.IsNull(BuildO) (os.DevNull, and case-insensitive
	// "NUL" on Windows) by resetting BuildO to "" — a compile-only build that
	// writes NO binary and supports any number of packages (see
	// cmd/go/internal/work/build.go). Verified by TestBuildVerifierMultiPackage.
	args := []string{"build", "-o", os.DevNull}
	if len(req.Criterion.Args) > 0 {
		args = append(args, req.Criterion.Args...)
	} else {
		args = append(args, "./...")
	}
	return runSimpleCommand(ctx, v.Kind(), req, "go", args, 0, "")
}

func runSimpleCommand(ctx context.Context, kind string, req VerifyRequest, bin string, args []string, expectExit int, mustContain string) ([]Evidence, error) {
	started := time.Now().UTC()
	cmd := exec.CommandContext(ctx, bin, args...)
	procgroup.Configure(cmd)
	cmd.Dir = req.WorkingDir
	cmd.Env = append(provider.ScrubEnv(os.Environ(), nil), req.Env...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	finished := time.Now().UTC()

	exitCode := 0
	if err != nil {
		exitCode = -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		}
	}
	artDig, artPath := WriteArtifact(req.ArtifactDir, kind+"-"+req.Criterion.ID, out.Bytes())

	status := StatusPassed
	summary := fmt.Sprintf("exited %d", exitCode)
	switch {
	case ctx.Err() != nil:
		status = StatusCancelled
		summary = fmt.Sprintf("cancelled/timeout: %v", ctx.Err())
	case exitCode == -1 && err != nil:
		status = StatusInfrastructureError
		summary = fmt.Sprintf("could not execute %q: %v", bin, err)
	case exitCode != expectExit:
		status = StatusFailed
		summary = fmt.Sprintf("exited %d (want %d): %s", exitCode, expectExit, compactOutput(out.String()))
	case mustContain != "" && !strings.Contains(out.String(), mustContain):
		status = StatusFailed
		summary = fmt.Sprintf("output missing required text %q", mustContain)
	}

	ev := Evidence{
		BaseSnapshotID:      req.BaseSnapshotID,
		CandidateSnapshotID: req.CandidateSnapshotID,
		PatchDigest:         req.PatchDigest,
		ValidationPlanID:    req.ValidationPlanID,
		CriterionID:         req.Criterion.ID,
		Provenance:          ProvenanceRuntimeObserved,
		Status:              status,
		Executor:            kind,
		Argv:                append([]string{bin}, args...),
		WorkingDir:          req.WorkingDir,
		EnvironmentDigest:   EnvironmentDigest(cmd.Env),
		ToolchainVersion:    runtime.Version(),
		ExitCode:            exitCode,
		StartedAt:           started,
		FinishedAt:          finished,
		ArtifactDigest:      artDig,
		ArtifactPath:        artPath,
		Scope:               strings.Join(append([]string{bin}, args...), " "),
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
