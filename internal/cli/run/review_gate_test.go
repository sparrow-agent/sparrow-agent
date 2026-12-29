package run

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/verification"
)

func TestReviewGateSessionOnStopCoexistenceAndRetries(t *testing.T) {
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	for name, content := range map[string]string{
		"go.mod":    "module example.com/rgs\n\ngo 1.24\n",
		"a.go":      "package rgs\nfunc A() int { return 1 }\n",
		"a_test.go": "package rgs\nimport \"testing\"\nfunc TestA(t *testing.T) { if A() != 1 { t.Fatal(\"bad\") } }\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRun := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitRun("init", "-b", "main")
	gitRun("config", "user.name", "T")
	gitRun("config", "user.email", "t@example.com")
	gitRun("add", ".")
	gitRun("commit", "-m", "init")

	s := NewReviewGateSession(true, "standard", dir, nil, func() bool { return true })
	if s == nil {
		t.Fatal("expected non-nil gate session")
	}
	followCalled := 0
	prevStopCalled := 0
	cfg := runtime.RunConfig{
		GetFollowUpMessages: func(ctx context.Context, ac *agentcore.AgentContext) []agentcore.AgentMessage {
			followCalled++
			return []agentcore.AgentMessage{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("scheduled reminder")}}}
		},
		OnStop: func(ctx context.Context, ac *agentcore.AgentContext) *runtime.StopDecision {
			prevStopCalled++
			return nil
		},
	}
	s.Install(&cfg)

	ctx := context.Background()
	s.BeginRun(ctx)
	// Break code -> gate blocks via OnStop, and prev Stop hook is deferred.
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("package rgs\nfunc A() int { return 2 }\n"), 0o644)
	dec := cfg.OnStop(ctx, nil)
	if dec == nil || !dec.Block || !strings.Contains(dec.Guidance, "go_test") || !strings.Contains(dec.Guidance, "TestA") {
		t.Fatalf("expected blocking OnStop decision, got %+v", dec)
	}
	if prevStopCalled != 0 {
		t.Fatalf("previous Stop hook should run after gate passes, ran %d times", prevStopCalled)
	}
	// Reminder follow-up seam is untouched by gate installation.
	if msgs := cfg.GetFollowUpMessages(ctx, nil); len(msgs) != 1 {
		t.Fatalf("GetFollowUpMessages must not be swallowed, got %v", msgs)
	}
	if followCalled != 1 {
		t.Fatalf("followCalled=%d", followCalled)
	}
	if len(s.DrainNotices()) != 1 || len(s.DrainNotices()) != 0 {
		t.Fatal("DrainNotices must return pending notices once and then empty")
	}
	if !s.VerificationFailed() {
		t.Fatal("expected VerificationFailed after gate failure")
	}

	// Fix -> gate passes and chains to previous Stop hook.
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("package rgs\nfunc A() int { return 3 - 2 }\n"), 0o644)
	dec = cfg.OnStop(ctx, nil)
	if dec != nil && dec.Block {
		t.Fatalf("expected pass, got %+v", dec)
	}
	if prevStopCalled != 1 {
		t.Fatalf("expected previous Stop hook to run after gate pass, got %d", prevStopCalled)
	}
	if s.VerificationFailed() || s.LastSummary() == "" {
		t.Fatalf("expected non-failed verified summary, got %q", s.LastSummary())
	}

	// Disabled or nil session is a safe no-op.
	disabled := NewReviewGateSession(false, "standard", dir, nil, nil)
	if disabled != nil {
		t.Fatal("disabled config must yield nil session")
	}
	var nilSess *ReviewGateSession
	nilSess.Install(&cfg)
	nilSess.BeginRun(ctx)
}

func TestSetupEnvBashOnlyReviewInvalidatesEvidenceAndRecordsMutation(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("bash not available on windows")
	}
	t.Setenv("OPENAI_API_KEY", "sk-test")
	t.Setenv("SPARROW_HOME", t.TempDir())
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/b\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package b\nvar X = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")

	policy := NewToolPolicy([]string{"bash"}, nil)
	policy.FromProfile = true

	cfg := pubconfig.Config{}
	env, err := SetupEnvWithDisabledPluginsAndConfig("gpt-4o-mini", "", "", "openai", "sk-test", false, true, "", nil, false, policy, dir, nil, &cfg)
	if err != nil {
		t.Fatalf("SetupEnvWithDisabledPluginsAndConfig: %v", err)
	}
	defer env.CloseSwarm(nil)
	defer env.CloseSemantic()
	if env.BashJobs != nil {
		defer env.BashJobs.KillAll()
	}

	gateSession := NewReviewGateSession(true, "standard", env.EffectiveToolRoot(), SnapshotRecorderFromTools(env.Tools), func() bool { return true })
	if gateSession == nil || gateSession.gate == nil {
		t.Fatal("expected non-nil ReviewGateSession")
	}
	evStore := gateSession.gate.EvidenceStore()
	evStore.Record(verification.Evidence{
		CandidateSnapshotID: "cand-bash",
		CriterionID:         "c1",
		Provenance:          verification.ProvenanceRuntimeObserved,
		Status:              verification.StatusPassed,
	})
	if !evStore.HasEffectivePass("cand-bash", "c1") {
		t.Fatal("expected recorded evidence to be effective before bash edit")
	}

	bashTool, ok := ToolRegistry(env.Tools).Get("bash")
	if !ok {
		t.Fatal("bash tool missing")
	}
	args, _ := json.Marshal(map[string]any{"command": "printf 'package b\\nvar X = 2\\n' > a.go"})
	res, err := bashTool.Execute(context.Background(), "1", args, nil)
	if err != nil || res.IsError {
		t.Fatalf("bash failed: res=%+v err=%v", res, err)
	}
	if evStore.HasEffectivePass("cand-bash", "c1") {
		t.Fatal("mutating a.go via bash must invalidate prior evidence under bash-only")
	}
}
