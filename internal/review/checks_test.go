package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const demoChecks = `version=1
[[checks]]
name="custom"
paths=["src/**/*.demo"]
command=["sh","run.sh"]
report="tap"
`

func TestVerifyProjectCheckSession(t *testing.T) {
	needTools(t, "sh")
	t.Setenv("SPARROW_HOME", t.TempDir())
	root := initGateTestRepo(t, map[string]string{checksPath: demoChecks, "src/x.demo": "bad", "run.sh": `if grep -q good src/x.demo;then echo 'ok 1 - contract';else echo 'not ok 1 - contract';fi`})
	ctx := context.Background()
	g := NewAcceptanceEngine(GateConfig{Cwd: root})
	g.BeginTask(ctx, "id", "fix contract", true)
	writeProject(t, root, "src/x.demo", "good")
	if len(g.Deliver(ctx, true)) != 0 {
		t.Fatal("tried fixing missing trust")
	}
	wantReport(t, g.LastSummary(), "--trust-config")
	if r := VerifyWorkspace(ctx, VerifyOptions{Cwd: root, RememberConfig: true}); !r.Passed {
		t.Fatal(r.Report)
	}
	wantReport(t, g.Verify(ctx, "id", "/verify --diff", true, false), "[satisfied]", "contract: fail → pass")
	g.BeginTask(ctx, "id", "update contract", true)
	writeProject(t, root, "src/x.demo", "broken")
	if len(g.Deliver(ctx, true)) != 1 {
		t.Fatal(g.LastSummary())
	}
	wantReport(t, g.LastOutcome().Report, "[violated]", "project/custom")
	writeProject(t, root, "src/x.demo", "good again")
	g.Deliver(ctx, true)
	wantReport(t, g.LastOutcome().Report, "[satisfied]")
	writeProject(t, root, checksPath, demoChecks+"\n# edited\n")
	wantReport(t, g.Verify(ctx, "id", "/verify --last", false, true), "STALE")
	wantReport(t, g.Verify(ctx, "id", "/verify", true, false), "--trust-config")
}
func TestVerifyProjectCheckFallbackAndTimeout(t *testing.T) {
	needTools(t, "sh", "python3")
	root := initGateTestRepo(t, map[string]string{checksPath: demoChecks + "timeout_seconds=1\n", "src/x.demo": "a", "run.sh": "sleep 15", "value.py": "x=1", "test_value.py": pythonTest})
	writeProject(t, root, "src/x.demo", "b")
	writeProject(t, root, "value.py", "x=2")
	start := time.Now()
	r := VerifyWorkspace(context.Background(), VerifyOptions{Cwd: root, Base: "HEAD", ApproveConfig: true, Timeout: 10 * time.Second})
	wantReport(t, r.Report, "[unknown]", "cancelled", "unittest passed")
	if time.Since(start) > 9*time.Second {
		t.Fatal("per-command cancellation failed")
	}
}
func TestVerifyProjectCheckValidation(t *testing.T) {
	root := t.TempDir()
	for _, cfg := range []string{demoChecks + "typo=true", demoChecks + "dir='../bad'", demoChecks + "timeout_seconds=-1", demoChecks + "[[checks]]\nname='custom'", strings.Replace(demoChecks, "tap", "unknown", 1), strings.Replace(demoChecks, "src/**/*.demo", "../x", 1), strings.Replace(demoChecks, "src/**/*.demo", "[", 1)} {
		writeProject(t, root, checksPath, cfg)
		if _, err := loadChecks(root); err == nil {
			t.Errorf("accepted %s", cfg)
		}
	}
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{{"a/**/x", "a/x", true}, {"a/**/x", "a/b/c/x", true}, {"a/*/x", "a/b/c/x", false}, {"a/**", "ab/x", false}, {"**/*.demo", "file.demo", true}} {
		if matchesPath(tc.pattern, tc.name) != tc.want {
			t.Error(tc)
		}
	}
	if err := os.Remove(filepath.Join(root, checksPath)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "untrusted"), filepath.Join(root, checksPath)); err == nil {
		if _, err := loadChecks(root); err == nil {
			t.Fatal("accepted symlink config")
		}
	}
}
func TestVerifyStandaloneDiscovery(t *testing.T) {
	needTools(t, "python3")
	root := initGateTestRepo(t, map[string]string{"api/requirements.txt": "", "api/value.py": "x=2", "api/test_value.py": pythonTest})
	r := VerifyWorkspace(context.Background(), VerifyOptions{Cwd: root})
	wantReport(t, r.Report, "[satisfied]", "python@api/unittest")
}

func TestVerifySkipInNewTestPreservesExistingCoverage(t *testing.T) {
	const original = "package p\nfunc TestOld(t *testing.T){ t.Error(1) }"
	const added = "\nfunc TestPlatform(t *testing.T){ if unsupported {t.Skip()} }"
	if hard, _ := detectTestWeakening(original, original+added); hard != "" {
		t.Fatal(hard)
	}
	changed := strings.Replace(original, "t.Error(1)", "t.Skip(); t.Error(1)", 1)
	if hard, _ := detectTestWeakening(original+added, changed+strings.Replace(added, "t.Skip()", "", 1)); hard == "" {
		t.Error("missed skip moved into an existing test")
	}
}

func TestVerifyTrustConfigKeyedByProjectRoot(t *testing.T) {
	needTools(t, "sh")
	t.Setenv("SPARROW_HOME", t.TempDir())
	root := initGateTestRepo(t, map[string]string{
		checksPath: `version=1
[[checks]]
name="contract"
command=["sh","run.sh"]
report="tap"
`,
		"run.sh": "echo 'ok 1 - contract'\n",
	})
	ctx := context.Background()
	if r := VerifyWorkspace(ctx, VerifyOptions{Cwd: root, RememberConfig: true}); !r.Passed {
		t.Fatalf("approving project config failed: %s", r.Report)
	}
	// Workspace mode runs the engine in a temporary candidate worktree, whose
	// path differs from the directory the user approved with --trust-config.
	worktree := filepath.Join(t.TempDir(), "cand")
	if out, err := exec.Command("git", "-C", root, "worktree", "add", "--detach", worktree, "HEAD").CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
	g := NewAcceptanceEngine(GateConfig{Cwd: worktree, TrustCwd: root, ManualOnly: true})
	g.BeginTask(ctx, "s", "edit project", true)
	// The candidate edits the project; the approved config digest still matches
	// because approvals are keyed by the project root, not the worktree path.
	writeProject(t, worktree, "run.sh", "echo 'ok 1 - contract'\n# edited\n")
	wantReport(t, g.Verify(ctx, "s", "/verify", true, false), "[satisfied]", "contract")
}
