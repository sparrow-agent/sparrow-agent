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

// runSimpleCommand executes a fixed argv (never through a shell) in its own
// process group. When req.Env is nil it inherits a credential-scrubbed parent
// environment; otherwise req.Env is treated as the complete child environment
// (callers pass CheckEnvironment()).
func runSimpleCommand(ctx context.Context, kind string, req VerifyRequest, bin string, args []string, expectExit int, mustContain string) ([]Evidence, error) {
	started := time.Now().UTC()
	cmd := exec.CommandContext(ctx, bin, args...)
	procgroup.Configure(cmd)
	cmd.Dir = req.WorkingDir
	if req.Env != nil {
		cmd.Env = append([]string(nil), req.Env...)
	} else {
		cmd.Env = append(provider.ScrubEnv(os.Environ(), nil), req.Env...)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	var diagnostics bytes.Buffer
	cmd.Stderr = &out
	if req.Criterion.Report != "" {
		cmd.Stderr = &diagnostics
	}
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
	raw := out.Bytes()
	if diagnostics.Len() > 0 {
		raw = append(append([]byte(nil), raw...), diagnostics.Bytes()...)
	}
	artDig, artPath := WriteArtifact(req.ArtifactDir, kind+"-"+req.Criterion.ID, raw)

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
		summary = fmt.Sprintf("exited %d (want %d)", exitCode, expectExit)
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
	if kind == "suite" && req.Criterion.Report != "" {
		classifyReport(&ev, req.Criterion, out.Bytes())
	} else if kind == "suite" {
		classifySuite(&ev, req.Criterion, out.String())
	}
	return []Evidence{ev}, nil
}
