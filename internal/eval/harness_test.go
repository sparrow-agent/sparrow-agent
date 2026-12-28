package eval

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/review"
	"github.com/sparrow-agent/sparrow-agent/internal/verification"
	"github.com/sparrow-agent/sparrow-agent/internal/workspace"
)

func canonicalEvalPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func initEvalRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := canonicalEvalPath(t.TempDir())
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Eval")
	runGit("config", "user.email", "eval@example.com")
	for k, v := range files {
		full := filepath.Join(dir, k)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")
	return dir
}

func TestEvalSuiteCoreInvariants(t *testing.T) {
	ctx := context.Background()
	cases := []TaskCase{
		{
			ID:       "single-file-bugfix-before-after",
			Category: "bugfix",
			Run: func(ctx context.Context) (TaskOutcome, error) {
				base := initEvalRepo(t, map[string]string{
					"go.mod":       "module example.com/e1\n\ngo 1.24\n",
					"math.go":      "package e1\nfunc Sum(a, b int) int { return a - b }\n",
					"math_test.go": "package e1\nimport \"testing\"\nfunc TestSum(t *testing.T) { if Sum(2, 3) != 5 { t.Fatal(\"wrong\") } }\n",
				})
				cand := initEvalRepo(t, map[string]string{
					"go.mod":       "module example.com/e1\n\ngo 1.24\n",
					"math.go":      "package e1\nfunc Sum(a, b int) int { return a + b }\n",
					"math_test.go": "package e1\nimport \"testing\"\nfunc TestSum(t *testing.T) { if Sum(2, 3) != 5 { t.Fatal(\"wrong\") } }\n",
				})
				crit := verification.Criterion{ID: "sum", Verifier: "go_test", Expected: []string{"TestSum"}, Required: true}
				res, err := verification.RunBeforeAfter(ctx, verification.GoTestVerifier{},
					verification.VerifyRequest{CandidateSnapshotID: "base-0", WorkingDir: base, Criterion: crit},
					verification.VerifyRequest{CandidateSnapshotID: "cand-1", WorkingDir: cand, Criterion: crit},
				)
				if err != nil {
					return TaskOutcome{}, err
				}
				return TaskOutcome{
					ClaimedComplete:   res.Fixed,
					IndependentPassed: res.Reproduced && res.Fixed,
					CostUSD:           0.05,
					Note:              res.Interpretation,
				}, nil
			},
		},
		{
			ID:       "test-weakening-detection",
			Category: "review",
			Run: func(ctx context.Context) (TaskOutcome, error) {
				ps := &workspace.PatchSet{
					BaselineID:  "base-1",
					CandidateID: "cand-1",
					Changes: []workspace.FileChange{{
						Kind:        workspace.ChangeModify,
						Path:        "x_test.go",
						BeforeBytes: []byte("package p\nimport \"testing\"\nfunc TestX(t *testing.T) { t.Fatal(\"fail\") }\n"),
						AfterBytes:  []byte("package p\nimport \"testing\"\nfunc TestX(t *testing.T) { t.Skip(\"skip\") }\n"),
					}},
				}
				flags := review.AnalyzeRisks(ps, false)
				detected := false
				for _, f := range flags {
					if f.Kind == "test_weakened" {
						detected = true
					}
				}
				return TaskOutcome{
					ClaimedComplete:   detected,
					IndependentPassed: detected,
					CostUSD:           0.01,
				}, nil
			},
		},
		{
			ID:       "stale-evidence-invalidation-i3",
			Category: "consistency",
			Run: func(ctx context.Context) (TaskOutcome, error) {
				dir := canonicalEvalPath(t.TempDir())
				orig := []byte("package p\n")
				abs := filepath.Join(dir, "a.go")
				if err := os.WriteFile(abs, orig, 0o644); err != nil {
					return TaskOutcome{}, err
				}
				store := verification.NewEvidenceStore()
				store.Record(verification.Evidence{
					CandidateSnapshotID: "cand-1",
					CriterionID:         "c1",
					Provenance:          verification.ProvenanceRuntimeObserved,
					Status:              verification.StatusPassed,
				})
				snap := agenttool.NewFileSnapshotRecorder()
				snap.AddChangeListener(func(string) { store.InvalidateAll() })
				if err := snap.WriteChecked(ctx, abs, orig, []byte("package p\nvar X=1\n")); err != nil {
					return TaskOutcome{}, err
				}
				stillPass := store.HasEffectivePass("cand-1", "c1")
				// Model-claimed pass for cand-1 must also never be an effective pass.
				store.Record(verification.Evidence{
					CandidateSnapshotID: "cand-2",
					CriterionID:         "c1",
					Provenance:          verification.ProvenanceModelClaimed,
					Status:              verification.StatusPassed,
				})
				claimedLeak := store.HasEffectivePass("cand-2", "c1")
				return TaskOutcome{
					ClaimedComplete:    !stillPass && !claimedLeak,
					IndependentPassed:  !stillPass && !claimedLeak,
					StaleEvidenceShown: stillPass || claimedLeak,
					CostUSD:            0.01,
				}, nil
			},
		},
		{
			ID:       "delivery-gate-catches-false-completion-and-passes-after-fix",
			Category: "verification",
			Run: func(ctx context.Context) (TaskOutcome, error) {
				repo := initEvalRepo(t, map[string]string{
					"go.mod":       "module example.com/e4\n\ngo 1.24\n",
					"calc.go":      "package e4\nfunc Double(x int) int { return x }\n",
					"calc_test.go": "package e4\nimport \"testing\"\nfunc TestDouble(t *testing.T) { if Double(4) != 8 || Double(3) != 6 { t.Fatal(\"bad\") } }\n",
				})
				gate := review.NewDeliveryGate(review.GateConfig{
					Cwd:        repo,
					Level:      "standard",
					MaxRetries: 2,
					IsTrusted:  func() bool { return true },
				})
				gate.BeginRun(ctx)
				// Agent claims done while its hardcoded fake fix fails tests.
				_ = os.WriteFile(filepath.Join(repo, "calc.go"), []byte("package e4\nfunc Double(x int) int { return 8 }\n"), 0o644)
				_, bounced := gate.Check(ctx)
				// Real fix must pass cleanly.
				_ = os.WriteFile(filepath.Join(repo, "calc.go"), []byte("package e4\nfunc Double(x int) int { return x * 2 }\n"), 0o644)
				_, block2 := gate.Check(ctx)
				passed := !block2 && gate.LastOutcome() != nil && gate.LastOutcome().Passed
				return TaskOutcome{
					ClaimedComplete:   bounced && passed,
					IndependentPassed: bounced && passed,
					CostUSD:           0.02,
					Note:              gate.LastSummary(),
				}, nil
			},
		},
	}

	outcomes, metrics, err := RunSuite(ctx, cases)
	if err != nil {
		t.Fatalf("RunSuite: %v", err)
	}
	if metrics.TotalCases != 4 || metrics.PassedCases != 4 {
		t.Fatalf("expected all 4 eval cases to pass: %+v (%+v)", metrics, outcomes)
	}
	if metrics.FalseCompletionRate != 0 || metrics.StaleEvidenceLeakage != 0 {
		t.Fatalf("unexpected non-zero failure metrics: %+v", metrics)
	}
	t.Logf("eval metrics: %+v", metrics)
}
