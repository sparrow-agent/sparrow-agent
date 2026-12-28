package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/verification"
	"github.com/sparrow-agent/sparrow-agent/internal/workspace"
)

func initGateTestRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := canonicalPath(t.TempDir())
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")
	return dir
}

func trustedGate(cfg GateConfig) GateConfig {
	if cfg.IsTrusted == nil {
		cfg.IsTrusted = func() bool { return true }
	}
	return cfg
}

func TestDeliveryGateSkipsNonGoAndReadOnlyRuns(t *testing.T) {
	dir := initGateTestRepo(t, map[string]string{
		"go.mod":    "module example.com/gate\n\ngo 1.24\n",
		"README.md": "# docs\n",
		"math.go":   "package gate\nfunc Add(a, b int) int { return a + b }\n",
	})
	g := NewDeliveryGate(trustedGate(GateConfig{Cwd: dir, Level: "standard"}))
	g.BeginRun(context.Background())

	if _, block := g.Check(context.Background()); block {
		t.Fatal("expected no bounce on read-only run")
	}
	if g.LastSummary() != "" {
		t.Fatalf("expected empty summary on read-only run, got %q", g.LastSummary())
	}

	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# updated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g.RecordMutationPath(filepath.Join(dir, "README.md"))
	if _, block := g.Check(context.Background()); block {
		t.Fatal("expected no bounce on doc-only edit")
	}
	if g.LastSummary() != "" {
		t.Fatalf("expected empty summary on doc-only edit, got %q", g.LastSummary())
	}
	if out := g.LastOutcome(); out != nil && out.Ran {
		t.Fatalf("verification must not run on doc-only edit, got %+v", out)
	}
}

func TestDeliveryGateUntrustedSkipsWithoutRunningCommands(t *testing.T) {
	dir := initGateTestRepo(t, map[string]string{
		"go.mod":  "module example.com/gate\n\ngo 1.24\n",
		"math.go": "package gate\nfunc Add(a, b int) int { return a + b }\n",
	})
	evStore := verification.NewEvidenceStore()
	g := NewDeliveryGate(GateConfig{
		Cwd:        dir,
		Level:      "standard",
		Evidence:   evStore,
		IsTrusted:  func() bool { return false },
		MaxRetries: 2,
	})
	g.BeginRun(context.Background())

	// Syntax-broken AND failing test: an untrusted workspace must not even run
	// `go build` (which would fail and tempt a bounce).
	broken := "package gate\nfunc Add(a, b int) int { return \"broken\" }\n"
	if err := os.WriteFile(filepath.Join(dir, "math.go"), []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	// Bash-style edit without RecordMutationPath must still be caught by baseline diff.
	guidance, block := g.Check(context.Background())
	if block || guidance != "" {
		t.Fatalf("untrusted workspace must never bounce, got block=%v guidance=%q", block, guidance)
	}
	out := g.LastOutcome()
	if out == nil || out.Ran || !out.Skipped || out.Passed || !strings.Contains(out.Summary, "not trusted") {
		t.Fatalf("expected untrusted skip outcome, got %+v", out)
	}
	if len(evStore.All()) != 0 {
		t.Fatalf("expected zero evidence from untrusted skip, got %+v", evStore.All())
	}
}

func TestDeliveryGateBouncesBashChangeThenPasses(t *testing.T) {
	dir := initGateTestRepo(t, map[string]string{
		"go.mod":       "module example.com/gate\n\ngo 1.24\n",
		"math.go":      "package gate\nfunc Add(a, b int) int { return a + b }\n",
		"math_test.go": "package gate\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(2, 3) != 5 { t.Fatal(\"bad\") } }\n",
	})
	evStore := verification.NewEvidenceStore()
	var notices []string
	g := NewDeliveryGate(trustedGate(GateConfig{
		Cwd:        dir,
		Level:      "standard",
		Evidence:   evStore,
		MaxRetries: 2,
		OnNotice:   func(s string) { notices = append(notices, s) },
	}))
	g.BeginRun(context.Background())

	// Introduce a failing bug via a Bash-style os.WriteFile (no RecordMutationPath).
	bad := "package gate\nfunc Add(a, b int) int { return a - b }\n"
	if err := os.WriteFile(filepath.Join(dir, "math.go"), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}

	guidance, block := g.Check(context.Background())
	if !block {
		t.Fatalf("expected bounce on failing Bash edit, got summary=%q", g.LastSummary())
	}
	if !strings.Contains(guidance, "go_test") || !strings.Contains(guidance, "TestAdd") {
		t.Fatalf("remediation prompt should name failing check and test, got:\n%s", guidance)
	}
	if len(notices) != 1 {
		t.Fatalf("expected 1 notice, got %v", notices)
	}

	// Fix the bug (distinct from baseline); gate must pass with version-bound evidence.
	fixed := "package gate\nfunc Add(a, b int) int { return b + a }\n"
	if err := os.WriteFile(filepath.Join(dir, "math.go"), []byte(fixed), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, block := g.Check(context.Background()); block {
		t.Fatalf("expected gate to pass after fix, got summary=%q", g.LastSummary())
	}
	if sum := g.LastSummary(); !strings.Contains(sum, "✓ Verified:") || !strings.Contains(sum, "go test") {
		t.Fatalf("expected verified build+test summary, got %q", sum)
	}
	// Reverting back to the exact baseline also clears a failed state cleanly.
	g2 := NewDeliveryGate(trustedGate(GateConfig{Cwd: dir, Level: "standard", MaxRetries: 2}))
	g2.BeginRun(context.Background())
	_ = os.WriteFile(filepath.Join(dir, "math.go"), []byte(bad), 0o644)
	_, b1 := g2.Check(context.Background())
	_ = os.WriteFile(filepath.Join(dir, "math.go"), []byte(fixed), 0o644)
	_, b2 := g2.Check(context.Background())
	if !b1 || b2 || !strings.Contains(g2.LastSummary(), "reverted to run baseline") {
		t.Fatalf("expected revert-to-baseline to clear failure, got b1=%v b2=%v summary=%q", b1, b2, g2.LastSummary())
	}
	out := g.LastOutcome()
	if out == nil || !out.Passed || !out.Ran {
		t.Fatalf("expected passed Ran outcome, got %+v", out)
	}
	all := evStore.All()
	if len(all) == 0 {
		t.Fatal("expected evidence recorded in store")
	}
	last := all[len(all)-1]
	if !last.IsEffectivePass(last.CandidateSnapshotID) || !evStore.HasEffectivePass(last.CandidateSnapshotID, "go_test") {
		t.Fatalf("expected effective go_test pass bound to candidate snapshot, got %+v", last)
	}
}

func TestDeliveryGateStaleEvidenceInvalidatedBySnapshotListener(t *testing.T) {
	dir := canonicalPath(t.TempDir())
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/gate\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "math.go"), []byte("package gate\nfunc Add(a, b int) int { return a + b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap := agenttool.NewFileSnapshotRecorder()
	evStore := verification.NewEvidenceStore()
	g := NewDeliveryGate(trustedGate(GateConfig{
		Cwd:      dir,
		Level:    "minimal",
		Evidence: evStore,
		Snap:     snap,
	}))
	ctx := context.Background()
	g.BeginRun(ctx)

	orig := "package gate\nfunc Add(a, b int) int { return a + b }\n"
	updated := "package gate\nfunc Add(a, b int) int { return a + b + 0 }\n"
	abs := filepath.Join(dir, "math.go")
	if err := snap.WriteChecked(ctx, abs, []byte(orig), []byte(updated)); err != nil {
		t.Fatalf("WriteChecked: %v", err)
	}
	if _, block := g.Check(ctx); block {
		t.Fatalf("expected pass, got %q", g.LastSummary())
	}
	all := evStore.All()
	if len(all) != 1 {
		t.Fatalf("expected 1 evidence item, got %d", len(all))
	}
	snapID := all[0].CandidateSnapshotID
	if !evStore.HasEffectivePass(snapID, "build") {
		t.Fatal("expected effective pass before further edit")
	}

	// Any write/edit via Snap invalidates prior evidence immediately (I3).
	next := "package gate\nfunc Add(a, b int) int { return a + b }\n"
	if err := snap.WriteChecked(ctx, abs, []byte(updated), []byte(next)); err != nil {
		t.Fatalf("WriteChecked 2: %v", err)
	}
	if evStore.HasEffectivePass(snapID, "build") {
		t.Fatal("prior evidence must be stale after file change")
	}
	foundStale := false
	for _, ev := range evStore.ForCandidate(snapID) {
		if ev.Status == verification.StatusStale {
			foundStale = true
		}
	}
	if !foundStale {
		t.Fatalf("expected StatusStale evidence for %s", snapID)
	}
}

func TestDeliveryGateBouncesWeakenedTest(t *testing.T) {
	dir := initGateTestRepo(t, map[string]string{
		"go.mod":       "module example.com/gate\n\ngo 1.24\n",
		"math.go":      "package gate\nfunc Add(a, b int) int { return a + b }\n",
		"math_test.go": "package gate\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(2, 3) != 5 { t.Fatal(\"bad\") } }\n",
	})
	g := NewDeliveryGate(trustedGate(GateConfig{Cwd: dir, Level: "standard", MaxRetries: 2}))
	g.BeginRun(context.Background())

	_ = os.WriteFile(filepath.Join(dir, "math_test.go"), []byte("package gate\nimport \"testing\"\nfunc TestAdd(t *testing.T) { t.Skip(\"skip\") }\n"), 0o644)
	guidance, block := g.Check(context.Background())
	if !block || !strings.Contains(guidance, "test_weakened") {
		t.Fatalf("expected test_weakened bounce, block=%v guidance=%s summary=%s", block, guidance, g.LastSummary())
	}
}

func TestAnalyzeRisksHardVsSoftWeakening(t *testing.T) {
	before := `package gate
import "testing"
func TestFoo(t *testing.T) {
	if err := do(); err != nil { t.Fatal(err) }
	if err := do(); err != nil { t.Errorf("%v", err) }
}
func do() error { return nil }
`
	afterSoft := `package gate
import "testing"
func TestFoo(t *testing.T) {
	_ = do()
	_ = do()
}
func do() error { return nil }
`
	ps := &workspace.PatchSet{Changes: []workspace.FileChange{{
		Kind: workspace.ChangeModify, Path: "math_test.go", BeforeBytes: []byte(before), AfterBytes: []byte(afterSoft),
	}}}
	flags := AnalyzeRisks(ps, true)
	for _, f := range flags {
		if f.Kind == "test_weakened" {
			t.Fatalf("assertion/err-check count change must be soft, got %+v", f)
		}
	}
	hasSoft := false
	for _, f := range flags {
		if f.Kind == "test_metrics_changed" {
			hasSoft = true
		}
	}
	if !hasSoft {
		t.Fatalf("expected soft test_metrics_changed flag, got %+v", flags)
	}

	afterHard := `package gate
import "testing"
func do() error { return nil }
`
	ps.Changes[0].AfterBytes = []byte(afterHard)
	flags = AnalyzeRisks(ps, true)
	hard := false
	for _, f := range flags {
		if f.Kind == "test_weakened" && f.Severity == "high" {
			hard = true
		}
	}
	if !hard {
		t.Fatalf("removing TestFoo must be hard test_weakened, got %+v", flags)
	}
}

func TestDeliveryGateRespectsMaxRetriesAndCancel(t *testing.T) {
	dir := initGateTestRepo(t, map[string]string{
		"go.mod": "module example.com/gate\n\ngo 1.24\n",
		"bad.go": "package gate\nfunc Ok() int { return 1 }\n",
	})
	g := NewDeliveryGate(trustedGate(GateConfig{Cwd: dir, Level: "minimal", MaxRetries: 2}))
	g.BeginRun(context.Background())

	_ = os.WriteFile(filepath.Join(dir, "bad.go"), []byte("package gate\nfunc Ok() int { return \"oops\" }\n"), 0o644)
	if _, block := g.Check(context.Background()); !block {
		t.Fatalf("expected bounce 1, got stop (summary=%q)", g.LastSummary())
	}
	// Unchanged content after bounce 1 must NOT bounce again (no infinite loop).
	if _, block := g.Check(context.Background()); block {
		t.Fatalf("unchanged content after bounce must not re-bounce, summary=%q", g.LastSummary())
	}
	// Failed fix attempt changing content triggers retry 2; then exhausted.
	_ = os.WriteFile(filepath.Join(dir, "bad.go"), []byte("package gate\nfunc Ok() int { return \"still-wrong\" }\n"), 0o644)
	if _, block := g.Check(context.Background()); !block {
		t.Fatalf("expected bounce 2 after content change, got stop (summary=%q)", g.LastSummary())
	}
	_ = os.WriteFile(filepath.Join(dir, "bad.go"), []byte("package gate\nfunc Ok() int { return true }\n"), 0o644)
	if _, block := g.Check(context.Background()); block {
		t.Fatalf("expected gate to stop after MaxRetries=2, summary=%q", g.LastSummary())
	}
	out := g.LastOutcome()
	if out == nil || out.Passed || !out.Ran || !strings.Contains(out.Summary, "⚠ Delivery gate unresolved after 2 retries") {
		t.Fatalf("unexpected exhausted outcome: %+v", out)
	}

	// Unchanged-after-bounce path: bounces once, then stops with clear unresolved
	// summary (not a stale "asking agent to fix" notice).
	g2 := NewDeliveryGate(trustedGate(GateConfig{Cwd: dir, Level: "minimal", MaxRetries: 2}))
	g2.BeginRun(context.Background())
	_ = os.WriteFile(filepath.Join(dir, "bad.go"), []byte("package gate\nfunc Ok() int { return \"still-bad\" }\n"), 0o644)
	if _, block := g2.Check(context.Background()); !block {
		t.Fatal("expected initial bounce")
	}
	if _, block := g2.Check(context.Background()); block {
		t.Fatal("unchanged candidate must not bounce twice")
	}
	if out2 := g2.LastOutcome(); out2 == nil || out2.Passed || !strings.Contains(out2.Summary, "code unchanged since failed check") {
		t.Fatalf("unexpected unchanged-after-bounce outcome: %+v", out2)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, block := g.Check(ctx); block {
		t.Fatal("expected nil decision on cancelled ctx")
	}
}

func TestDeliveryGateTimeoutIsNotBounced(t *testing.T) {
	dir := initGateTestRepo(t, map[string]string{
		"go.mod": "module example.com/gate\n\ngo 1.24\n",
		"ok.go":  "package gate\nfunc Ok() int { return 1 }\n",
	})
	g := NewDeliveryGate(trustedGate(GateConfig{
		Cwd:        dir,
		Level:      "minimal",
		MaxRetries: 2,
		Timeout:    1, // 1ns forces immediate timeout on build
	}))
	g.BeginRun(context.Background())
	_ = os.WriteFile(filepath.Join(dir, "ok.go"), []byte("package gate\nfunc Ok() int { return 2 }\n"), 0o644)

	if _, block := g.Check(context.Background()); block {
		t.Fatalf("timeout/environment failure must not bounce model, summary=%q", g.LastSummary())
	}
	out := g.LastOutcome()
	if out == nil || !out.Ran || out.Passed || !strings.Contains(out.Summary, "could not complete") {
		t.Fatalf("expected Ran non-pass inconclusive timeout outcome, got %+v", out)
	}
}

func TestDeliveryGateNonGitUsesMutations(t *testing.T) {
	dir := canonicalPath(t.TempDir())
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/nogit\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package nogit\nfunc A() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g := NewDeliveryGate(trustedGate(GateConfig{Cwd: dir, Level: "minimal", MaxRetries: 2}))
	g.BeginRun(context.Background())

	// Bash-only edit in a non-git dir is outside write/edit tracking: document and
	// assert no crash; write/edit mutation tracking detects it.
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("package nogit\nfunc A() int { return \"bad\" }\n"), 0o644)
	g.RecordMutationPath(filepath.Join(dir, "a.go"))
	if _, block := g.Check(context.Background()); !block {
		t.Fatalf("expected non-git write/edit tracked mutation to be verified and bounced, summary=%q", g.LastSummary())
	}
	if _, block := g.Check(context.Background()); block {
		t.Fatalf("unchanged broken state must not loop infinitely: %q", g.LastSummary())
	}
	if sum := g.LastSummary(); !strings.Contains(sum, "Delivery gate") {
		t.Fatalf("expected failure summary retained, got %q", sum)
	}
}

func TestDeliveryGateThoroughRaceLevel(t *testing.T) {
	dir := initGateTestRepo(t, map[string]string{
		"go.mod":       "module example.com/gate\n\ngo 1.24\n",
		"math.go":      "package gate\nfunc Add(a, b int) int { return a + b }\n",
		"math_test.go": "package gate\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(2, 3) != 5 { t.Fatal(\"bad\") } }\n",
	})
	g := NewDeliveryGate(trustedGate(GateConfig{Cwd: dir, Level: "thorough", MaxRetries: 2, Timeout: 3 * time.Minute}))
	g.BeginRun(context.Background())
	_ = os.WriteFile(filepath.Join(dir, "math.go"), []byte("package gate\nfunc Add(a, b int) int { return b + a }\n"), 0o644)
	if _, block := g.Check(context.Background()); block {
		t.Fatalf("expected thorough pass, got summary=%q", g.LastSummary())
	}
	sum := g.LastSummary()
	supported, _ := raceSupported()
	if supported && !strings.Contains(sum, "-race") {
		t.Fatalf("thorough supported platform must report -race pass, got %q", sum)
	}
	if !supported && !strings.Contains(sum, "race unavailable") {
		t.Fatalf("unsupported platform must note race unavailable, got %q", sum)
	}
	if g.LastOutcome() == nil || !g.LastOutcome().Passed {
		t.Fatalf("expected passed outcome, got %+v", g.LastOutcome())
	}
}

func TestDeliveryGateTestOnlyDirectoryDoesNotFailBuild(t *testing.T) {
	// Pure _test.go package dir (e.g. external black-box test-only folder with
	// no non-test .go files at all) must not fail go build.
	dir := initGateTestRepo(t, map[string]string{
		"go.mod":          "module example.com/gate\n\ngo 1.24\n",
		"math.go":         "package gate\nfunc Add(a, b int) int { return a + b }\n",
		"itest/x_test.go": "package itest\nimport \"testing\"\nfunc TestSmoke(t *testing.T) { if 1+1 != 2 { t.Fatal(\"no\") } }\n",
	})
	g := NewDeliveryGate(trustedGate(GateConfig{Cwd: dir, Level: "standard", MaxRetries: 2}))
	g.BeginRun(context.Background())
	_ = os.WriteFile(filepath.Join(dir, "itest/x_test.go"), []byte("package itest\nimport \"testing\"\nfunc TestSmoke(t *testing.T) { t.Log(\"ok\") }\n"), 0o644)

	if _, block := g.Check(context.Background()); block {
		t.Fatalf("test-only directory change must not bounce on build: %s", g.LastSummary())
	}
	if !g.LastOutcome().Passed {
		t.Fatalf("expected passed outcome, summary=%s", g.LastSummary())
	}
	if strings.Contains(g.LastSummary(), "no non-test") {
		t.Fatalf("unexpected build error summary: %s", g.LastSummary())
	}
}

func TestDeliveryGateNonGitSnapshotRiskDiffAndRenamePackages(t *testing.T) {
	// Non-git directory: write via Snap so PreChangeContent supplies real before
	// bytes; weakening a test in a non-git dir must trigger test_weakened bounce.
	nonGit := canonicalPath(t.TempDir())
	for k, v := range map[string]string{
		"go.mod":       "module example.com/ng\n\ngo 1.24\n",
		"math.go":      "package ng\nfunc Add(a, b int) int { return a + b }\n",
		"math_test.go": "package ng\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(1, 2) != 3 { t.Fatal(\"bad\") } }\n",
	} {
		if err := os.WriteFile(filepath.Join(nonGit, k), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snap := agenttool.NewFileSnapshotRecorder()
	g := NewDeliveryGate(trustedGate(GateConfig{Cwd: nonGit, Level: "standard", MaxRetries: 2, Snap: snap}))
	g.BeginRun(context.Background())
	origTest := "package ng\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(1, 2) != 3 { t.Fatal(\"bad\") } }\n"
	weakTest := "package ng\nimport \"testing\"\nfunc TestAdd(t *testing.T) { t.Skip(\"skip\") }\n"
	if err := snap.WriteChecked(context.Background(), filepath.Join(nonGit, "math_test.go"), []byte(origTest), []byte(weakTest)); err != nil {
		t.Fatalf("WriteChecked: %v", err)
	}
	guidance, block := g.Check(context.Background())
	if !block || !strings.Contains(guidance, "test_weakened") {
		t.Fatalf("non-git Snap mutation should detect test_weakened via pre-image diff, block=%v guidance=%s", block, guidance)
	}

	// Git rename across packages: OldPath package must be included in pkgs.
	dir := initGateTestRepo(t, map[string]string{
		"go.mod":    "module example.com/gate\n\ngo 1.24\n",
		"p1/a.go":   "package p1\nfunc Helper() int { return 1 }\n",
		"p1/b.go":   "package p1\nvar X = Helper()\n",
		"p2/doc.go": "package p2\n",
	})
	g2 := NewDeliveryGate(trustedGate(GateConfig{Cwd: dir, Level: "minimal", MaxRetries: 2}))
	g2.BeginRun(context.Background())
	if err := os.Rename(filepath.Join(dir, "p1/a.go"), filepath.Join(dir, "p2/a.go")); err != nil {
		t.Fatal(err)
	}
	_, _, pkgs, _ := g2.collectCandidate(context.Background())
	joined := strings.Join(pkgs, ",")
	if !strings.Contains(joined, "./p1") || !strings.Contains(joined, "./p2") {
		t.Fatalf("rename across packages must include both old and new package dirs, got %v", pkgs)
	}
}
