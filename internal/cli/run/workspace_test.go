package run

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/workspace"
)

func wsGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	base := []string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}
	cmd := exec.Command("git", append(base, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func wsRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	wsGit(t, dir, "init")
	wsWrite(t, filepath.Join(dir, "tracked.txt"), "base tracked\n")
	wsWrite(t, filepath.Join(dir, "dirty-other.txt"), "base dirty other\n")
	wsGit(t, dir, "add", ".")
	wsGit(t, dir, "commit", "-m", "init")
	wsWrite(t, filepath.Join(dir, "dirty-other.txt"), "USER DIRTY OTHER\n")
	wsWrite(t, filepath.Join(dir, "user-uncommitted.txt"), "USER UNCOMMITTED NEW\n")
	return dir
}

func wsWrite(t *testing.T, p, c string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
		t.Fatal(err)
	}
}

func wsRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func setupTestWorktreeEnv(t *testing.T, repo string) Env {
	t.Helper()
	t.Setenv("SPARROW_HOME", filepath.Join(t.TempDir(), "home"))
	cfg := pubconfig.Config{Workspace: pubconfig.WorkspaceConfig{Mode: "worktree"}}
	env, err := SetupEnvWithDisabledPluginsAndConfig("gpt-4o", "", "", "openai", "k", false, true, "", nil, false, ToolPolicy{}, repo, nil, &cfg)
	if err != nil {
		t.Fatalf("SetupEnv worktree: %v", err)
	}
	t.Cleanup(func() {
		if env.BashJobs != nil {
			env.BashJobs.KillAll()
		}
		wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, _ = env.CloseWorkspace(wctx, false)
		cancel()
	})
	return env
}

func TestWorktreeRejectsNoTools(t *testing.T) {
	repo := wsRepo(t)
	t.Setenv("SPARROW_HOME", t.TempDir())
	cfg := pubconfig.Config{Workspace: pubconfig.WorkspaceConfig{Mode: "worktree"}}
	if _, err := SetupEnvWithDisabledPluginsAndConfig("gpt-4o", "", "", "openai", "k", true, true, "", nil, false, ToolPolicy{}, repo, nil, &cfg); err == nil {
		t.Fatal("expected worktree + noTools to return error")
	}
}

func findBashTool(t *testing.T, tools []agentcore.AgentTool) *agenttool.BashTool {
	t.Helper()
	for _, tl := range tools {
		if b, ok := tl.(*agenttool.BashTool); ok {
			return b
		}
	}
	t.Fatal("no BashTool found")
	return nil
}

func TestWorktreeCandidateToolsBashAndChildRoots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix shell test")
	}
	repo := wsRepo(t)
	env := setupTestWorktreeEnv(t, repo)
	candDir := env.WorkspaceDir
	if env.Workspace == nil || candDir == "" || candDir == repo {
		t.Fatalf("candidate dir not set: WorkspaceDir=%q", candDir)
	}
	// Baseline contains user's uncommitted tracked/untracked changes in candidate.
	if got := wsRead(t, filepath.Join(candDir, "dirty-other.txt")); got != "USER DIRTY OTHER\n" {
		t.Fatalf("candidate missing dirty baseline: %q", got)
	}
	if got := wsRead(t, filepath.Join(candDir, "user-uncommitted.txt")); got != "USER UNCOMMITTED NEW\n" {
		t.Fatalf("candidate missing untracked baseline: %q", got)
	}

	// Write/Edit file roots restricted to candidate; child task tools too.
	for _, tl := range env.Tools {
		if w, ok := tl.(*agenttool.WriteTool); ok {
			if w.Root != candDir || len(w.ExtraRoots) != 0 {
				t.Fatalf("WriteTool root/extraRoots = %q %v", w.Root, w.ExtraRoots)
			}
		}
	}
	childCfg := env.subagentCtx.buildRunConfig(candDir, ToolPolicy{})
	for _, tl := range childCfg.Batch.ToolExecutorConfig.Registry.List() {
		switch c := tl.(type) {
		case *agenttool.WriteTool:
			if c.Root != candDir {
				t.Fatalf("task child WriteTool root = %q, want candidate %q", c.Root, candDir)
			}
		case *agenttool.BashTool:
			if c.Dir != candDir {
				t.Fatalf("task child BashTool dir = %q, want candidate %q", c.Dir, candDir)
			}
		}
	}
	if !strings.Contains(env.SysPrompt, candDir) {
		t.Fatal("system prompt environment working directory does not mention candidate dir")
	}

	// Bash runs with cwd = candidateDir: relative output goes to candidate only.
	bash := findBashTool(t, env.Tools)
	res, err := bash.Execute(context.Background(), "b1", json.RawMessage(`{"command":"pwd; printf 'from-bash\\n' > bash-new.txt"}`), nil)
	if err != nil || res.IsError {
		t.Fatalf("bash failed: %v %s", err, agentcore.ContentToText(res.Content))
	}
	if got := wsRead(t, filepath.Join(candDir, "bash-new.txt")); got != "from-bash\n" {
		t.Fatalf("bash-new.txt in candidate = %q", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "bash-new.txt")); !os.IsNotExist(err) {
		t.Fatal("bash file appeared in ORIGINAL repository before apply")
	}

	// Explicit Apply brings candidate changes into original repo, preserving
	// unrelated pre-existing user dirty changes untouched.
	writeRes, err := writeToolCall(env.Tools, "tracked.txt", "CANDIDATE TRACKED\n")
	if err != nil || writeRes.IsError {
		t.Fatalf("write in candidate failed: %v %s", err, agentcore.ContentToText(writeRes.Content))
	}
	if got := wsRead(t, filepath.Join(repo, "tracked.txt")); got != "base tracked\n" {
		t.Fatalf("original tracked.txt modified before apply: %q", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	msg, err := env.Workspace.Apply(ctx)
	if err != nil {
		t.Fatalf("Apply: %v (%s)", err, msg)
	}
	if got := wsRead(t, filepath.Join(repo, "tracked.txt")); got != "CANDIDATE TRACKED\n" {
		t.Fatalf("original after apply = %q", got)
	}
	if got := wsRead(t, filepath.Join(repo, "bash-new.txt")); got != "from-bash\n" {
		t.Fatalf("bash-created candidate file not applied to original: %q", got)
	}
	if got := wsRead(t, filepath.Join(repo, "dirty-other.txt")); got != "USER DIRTY OTHER\n" {
		t.Fatalf("pre-existing dirty file clobbered: %q", got)
	}

	// Exit close cleans candidate directory.
	cdir := env.Workspace.Candidate.Dir
	wsDirExists := true
	_, statErr := os.Stat(cdir)
	wsDirExists = statErr == nil
	if wsDirExists {
		s, _ := env.CloseWorkspace(ctx, false)
		_ = s
	}
	if _, err := os.Stat(cdir); !os.IsNotExist(err) {
		t.Fatalf("candidate directory not removed on close: %v", err)
	}
}

func writeToolCall(tools []agentcore.AgentTool, path, content string) (agentcore.AgentToolResult, error) {
	for _, tl := range tools {
		if w, ok := tl.(*agenttool.WriteTool); ok {
			args, _ := json.Marshal(map[string]string{"path": path, "content": content})
			return w.Execute(context.Background(), "w1", args, nil)
		}
	}
	return agentcore.AgentToolResult{}, nil
}

func TestWorktreeDiscardAndExitBundleWithoutApply(t *testing.T) {
	repo := wsRepo(t)
	env := setupTestWorktreeEnv(t, repo)
	cdir := env.Workspace.ToolRoot()

	// Candidate changes then Discard resets candidate to baseline without touching original.
	if wr, err := writeToolCall(env.Tools, "tracked.txt", "TO DISCARD\n"); err != nil || wr.IsError {
		t.Fatalf("write before discard: %v %s", err, agentcore.ContentToText(wr.Content))
	}
	msg, err := env.Workspace.Discard(t.Context())
	if err != nil {
		t.Fatalf("Discard: %v %s", err, msg)
	}
	if got := wsRead(t, filepath.Join(cdir, "tracked.txt")); got != "base tracked\n" {
		t.Fatalf("candidate after discard = %q", got)
	}
	if got := wsRead(t, filepath.Join(repo, "tracked.txt")); got != "base tracked\n" {
		t.Fatalf("original touched by discard: %q", got)
	}

	// New candidate change left unapplied at Close(false): bundle saved and original untouched.
	if wr, err := writeToolCall(env.Tools, "tracked.txt", "UNAPPLIED WORK\n"); err != nil || wr.IsError {
		t.Fatalf("write after discard: %v %s", err, agentcore.ContentToText(wr.Content))
	}
	wsGit(t, cdir, "commit", "-m", "save", "--", "tracked.txt")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	summary, err := env.CloseWorkspace(ctx, false)
	if err != nil {
		t.Fatalf("Close: %v (%s)", err, summary)
	}
	if got := wsRead(t, filepath.Join(repo, "tracked.txt")); got != "base tracked\n" {
		t.Fatalf("original modified on non-applying exit: %q", got)
	}
	// Locate saved JSON bundle path from summary.
	for _, line := range strings.Split(summary, "\n") {
		if strings.Contains(line, "unapplied candidate changes saved") {
			path := strings.Fields(strings.SplitN(line, ": ", 2)[1])[0]
			ps, lerr := workspace.LoadPatchBundle(path)
			if lerr != nil || ps.IsEmpty() {
				t.Fatalf("load exit bundle failed: ps=%v err=%v", ps, lerr)
			}
		}
	}
	if !strings.Contains(summary, ".json") {
		t.Fatalf("exit summary missing bundle path: %s", summary)
	}
	if _, err := os.Stat(cdir); !os.IsNotExist(err) {
		t.Fatalf("candidate dir not cleaned on exit: %v", err)
	}
}

func TestWorktreeExitAutoApplyConflictReturnsErrorAndKeepsOriginal(t *testing.T) {
	repo := wsRepo(t)
	env := setupTestWorktreeEnv(t, repo)
	cdir := env.Workspace.ToolRoot()
	if _, err := writeToolCall(env.Tools, "tracked.txt", "CANDIDATE CHANGE\n"); err != nil {
		t.Fatal(err)
	}
	// External modification of the same path in original.
	wsWrite(t, filepath.Join(repo, "tracked.txt"), "EXTERNAL USER CHANGE\n")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := env.CloseWorkspace(ctx, true)
	if err == nil {
		t.Fatal("expected error on auto-apply conflict")
	}
	if got := wsRead(t, filepath.Join(repo, "tracked.txt")); got != "EXTERNAL USER CHANGE\n" {
		t.Fatalf("conflicting auto-apply overwrote external edit: %q", got)
	}
	// Failed auto-apply preserves candidate on disk AND saves a bundle (no loss).
	if _, err := os.Stat(cdir); err != nil {
		t.Fatalf("candidate dir must be PRESERVED after failed auto-apply: %v", err)
	}
}

func TestWorktreeSequentialApplyAndDeltaBundle(t *testing.T) {
	repo := wsRepo(t)
	env := setupTestWorktreeEnv(t, repo)
	wsWriteFile := func(s string) {
		if wr, err := writeToolCall(env.Tools, "tracked.txt", s); err != nil || wr.IsError {
			t.Fatalf("write %q: %v", s, err)
		}
	}
	wsWriteFile("v1\n")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := env.Workspace.Apply(ctx); err != nil {
		t.Fatalf("apply 1: %v", err)
	}
	if got := wsRead(t, filepath.Join(repo, "tracked.txt")); got != "v1\n" {
		t.Fatalf("after apply1 = %q", got)
	}
	// Second edit + second Apply works (no false already-applied early exit).
	wsWriteFile("v2\n")
	if _, err := env.Workspace.Apply(ctx); err != nil {
		t.Fatalf("apply 2: %v", err)
	}
	if got := wsRead(t, filepath.Join(repo, "tracked.txt")); got != "v2\n" {
		t.Fatalf("after apply2 = %q", got)
	}
	// Third edit left unapplied at Close -> bundle carries only v2->v3 delta and
	// can be applied cleanly on top of original (which has v2).
	wsWriteFile("v3\n")
	summary, err := env.CloseWorkspace(ctx, false)
	if err != nil {
		t.Fatalf("Close: %v %s", err, summary)
	}
	if got := wsRead(t, filepath.Join(repo, "tracked.txt")); got != "v2\n" {
		t.Fatalf("non-auto Close modified original: %q", got)
	}
	var bundlePath string
	for _, line := range strings.Split(summary, "\n") {
		if strings.Contains(line, "unapplied candidate changes saved") {
			bundlePath = strings.Fields(strings.SplitN(line, ": ", 2)[1])[0]
		}
	}
	if bundlePath == "" {
		t.Fatalf("no delta bundle saved after prior apply: %s", summary)
	}
	ps, err := workspace.LoadPatchBundle(bundlePath)
	if err != nil || ps.IsEmpty() {
		t.Fatalf("load delta bundle: %v", err)
	}
	if _, err := workspace.ApplyPatchBundle(repo, ps, filepath.Join(t.TempDir(), "j")); err != nil {
		t.Fatalf("apply post-apply delta bundle on top of v2: %v", err)
	}
	if got := wsRead(t, filepath.Join(repo, "tracked.txt")); got != "v3\n" {
		t.Fatalf("delta bundle apply result = %q, want v3", got)
	}
}

func TestWorktreeClosePreservesCandidateWhenBundleSaveFails(t *testing.T) {
	env := setupTestWorktreeEnv(t, wsRepo(t))
	if _, err := writeToolCall(env.Tools, "tracked.txt", "work to preserve\n"); err != nil {
		t.Fatal(err)
	}
	// Point bundleDir under an existing regular file so MkdirAll fails (ENOTDIR).
	blocker := filepath.Join(t.TempDir(), "regular-file")
	wsWrite(t, blocker, "not a dir")
	env.Workspace.bundleDir = filepath.Join(blocker, "bundles")
	cdir := env.Workspace.Candidate.Dir

	summary, err := env.CloseWorkspace(context.Background(), false)
	if err == nil {
		t.Fatalf("expected non-nil error when bundle save fails, summary=%s", summary)
	}
	if _, serr := os.Stat(cdir); serr != nil {
		t.Fatalf("candidate must NOT be destroyed when bundle save failed: %v", serr)
	}
	if got := wsRead(t, filepath.Join(cdir, "tracked.txt")); got != "work to preserve\n" {
		t.Fatalf("candidate content lost: %q", got)
	}
}

func TestWorktreeFromSubdirectoryAlignsOrigRootAndPatches(t *testing.T) {
	repo := wsRepo(t)
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	wsWrite(t, filepath.Join(sub, "inner.txt"), "base inner\n")
	wsGit(t, repo, "add", "sub/inner.txt")
	wsGit(t, repo, "commit", "-m", "add sub file")

	t.Setenv("SPARROW_HOME", t.TempDir())
	cfg := pubconfig.Config{Workspace: pubconfig.WorkspaceConfig{Mode: "worktree"}}
	// Launch with workingDir = repo/sub (repository subdirectory).
	env, err := SetupEnvWithDisabledPluginsAndConfig("gpt-4o", "", "", "openai", "k", false, true, "", nil, false, ToolPolicy{}, sub, nil, &cfg)
	if err != nil {
		t.Fatalf("SetupEnv from subdir: %v", err)
	}
	defer func() {
		if env.BashJobs != nil {
			env.BashJobs.KillAll()
		}
	}()
	candTop := env.Workspace.ToolRoot()
	// OrigRoot is the repo toplevel, aligned with candidate root.
	if env.Workspace.OrigRoot != env.Workspace.Baseline.RepoRoot {
		t.Fatalf("OrigRoot = %q, baseline root = %q", env.Workspace.OrigRoot, env.Workspace.Baseline.RepoRoot)
	}
	// Write path relative to candidate root (as model sees candidate root in prompt).
	wr, werr := writeToolCall(env.Tools, "sub/inner.txt", "EDITED INNER\n")
	if werr != nil || wr.IsError {
		t.Fatalf("write in candidate: %v %s", werr, agentcore.ContentToText(wr.Content))
	}
	// mapToolDir maps original launch subdir correctly into candidate subdir.
	if got := env.Workspace.mapToolDir(sub); got != filepath.Join(candTop, "sub") {
		t.Fatalf("mapToolDir(sub) = %q, want %q", got, filepath.Join(candTop, "sub"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := env.Workspace.Apply(ctx); err != nil {
		t.Fatalf("Apply from subdir session: %v", err)
	}
	if got := wsRead(t, filepath.Join(sub, "inner.txt")); got != "EDITED INNER\n" {
		t.Fatalf("original sub/inner.txt after apply = %q", got)
	}
	if _, err := os.Stat(filepath.Join(sub, "sub")); !os.IsNotExist(err) {
		t.Fatal("erroneous sub/sub path was created in original")
	}
	_, _ = env.CloseWorkspace(ctx, false)
}

func TestWorktreeCloseWaitsBackgroundJobsAndRemovesDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix shell test")
	}
	env := setupTestWorktreeEnv(t, wsRepo(t))
	bash := findBashTool(t, env.Tools)
	res, err := bash.Execute(context.Background(), "bg", json.RawMessage(`{"command":"sleep 30","run_in_background":true}`), nil)
	if err != nil || res.IsError {
		t.Fatalf("start background: %v %s", err, agentcore.ContentToText(res.Content))
	}
	jobs := bash.Jobs
	cdir := env.Workspace.ToolRoot()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := env.CloseWorkspace(ctx, false); err != nil {
		t.Fatalf("CloseWorkspace: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("CloseWorkspace blocked on background sleep too long: %v", elapsed)
	}
	for _, j := range jobs.List() {
		select {
		case <-j.Done():
		default:
			t.Fatalf("background job %s not reaped before worktree removal", j.ID)
		}
	}
	if _, err := os.Stat(cdir); !os.IsNotExist(err) {
		t.Fatalf("worktree directory still present: %v", err)
	}
}

func TestIgnoredFilesWarning(t *testing.T) {
	repo := wsRepo(t)
	wsWrite(t, filepath.Join(repo, ".gitignore"), ".env.local\nnode_modules/\n.venv/\n")
	wsGit(t, repo, "add", ".gitignore")
	wsGit(t, repo, "commit", "-m", "ignore")
	env := setupTestWorktreeEnv(t, repo)
	dir := env.Workspace.Candidate.Dir
	wsWrite(t, filepath.Join(dir, ".env.local"), "sensitive")
	for _, name := range []string{"node_modules", ".venv"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0755); err != nil {
			t.Fatal(err)
		}
		wsWrite(t, filepath.Join(dir, name, "large"), "data")
	}
	status := env.Workspace.Status()
	diff, err := env.Workspace.Diff(t.Context())
	if err != nil || strings.Contains(diff, ".env.local") {
		t.Fatal(diff, err)
	}
	summary, err := env.CloseWorkspace(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{status, summary} {
		if !strings.Contains(s, "1 ignored file") || !strings.Contains(s, ".env.local") || strings.Contains(s, "large") || strings.Contains(s, "sensitive") {
			t.Fatal(s)
		}
	}
}

func TestWorkspaceAppliesCommittedEdit(t *testing.T) {
	root := wsRepo(t)
	env := setupTestWorktreeEnv(t, root)
	defer env.CloseSwarm(nil)
	dir := env.Workspace.Candidate.Dir
	wsWrite(t, filepath.Join(dir, "tracked.txt"), "new")
	wsGit(t, dir, "commit", "-m", "update", "--", "tracked.txt")
	_, err := env.CloseWorkspace(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if wsRead(t, filepath.Join(root, "tracked.txt")) != "new" {
		t.Error("committed change absent")
	}
}

func TestWorkspaceRejectsLateEdit(t *testing.T) {
	root := wsRepo(t)
	wsWrite(t, filepath.Join(root, "go.mod"), "module example.org/p\n\ngo 1.22\n")
	env := setupTestWorktreeEnv(t, root)
	defer env.CloseSwarm(nil)
	dir := env.Workspace.Candidate.Dir
	ctx := context.Background()
	g := NewReviewGateSession(true, "minimal", dir, nil, func() bool { return true })
	g.BeginRun(ctx)
	wsWrite(t, filepath.Join(dir, "x.go"), "package p\n")
	g.gate.Check(ctx)
	if !strings.Contains(g.LastSummary(), "PASS") {
		t.Fatal(g.LastSummary())
	}
	wsWrite(t, filepath.Join(dir, "x.go"), "broken")
	_, err := env.Workspace.CloseWithReview(ctx, true, g)
	if err == nil {
		t.Fatal("expected stale review rejection")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "x.go")); string(b) == "broken" {
		t.Error("unverified late edit applied")
	}
}

func TestWorkspaceRejectsPermissionConflict(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	root := wsRepo(t)
	p := filepath.Join(root, "tracked.txt")
	// Ensure this really is a mode change even under umask 077.
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	env := setupTestWorktreeEnv(t, root)
	defer env.CloseSwarm(nil)
	wsWrite(t, filepath.Join(env.Workspace.Candidate.Dir, "tracked.txt"), "new")
	if err := os.Chmod(p, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := env.CloseWorkspace(context.Background(), true)
	defer env.Workspace.Manager.Destroy(t.Context(), env.Workspace.Candidate)
	st, statErr := os.Stat(p)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if err == nil || st.Mode().Perm() != 0600 {
		t.Errorf("0600 became %o err=%v", st.Mode().Perm(), err)
	}
}

func TestWorkspaceCleanModeDelivery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	for _, delivery := range []string{"explicit", "auto", "bundle"} {
		t.Run(delivery, func(t *testing.T) {
			repo := wsRepo(t)
			ctx := t.Context()
			modes := map[string]os.FileMode{"private": 0600, "script": 0700, "normal": 0644, "normal script": 0755}
			for name, mode := range modes {
				path := filepath.Join(repo, name)
				wsWrite(t, path, "initial")
				if err := os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
			}
			wsGit(t, repo, "add", "--", "private", "script", "normal", "normal script")
			wsGit(t, repo, "commit", "-m", "add tracked files")
			env := setupTestWorktreeEnv(t, repo)
			defer env.CloseSwarm(nil)
			check := func(dir, text string) {
				t.Helper()
				for name, want := range modes {
					path := filepath.Join(dir, name)
					st, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					if got := st.Mode().Perm(); got != want {
						t.Fatalf("%s mode %o want %o", path, got, want)
					}
					if got := wsRead(t, path); got != text {
						t.Fatalf("%s = %q", path, got)
					}
				}
			}
			check(env.Workspace.ToolRoot(), "initial")
			for name := range modes {
				if result, err := writeToolCall(env.Tools, name, "edited"); err != nil || result.IsError {
					t.Fatalf("write %s: %v %v", name, err, result)
				}
			}
			check(env.Workspace.ToolRoot(), "edited")
			check(repo, "initial")
			switch delivery {
			case "explicit":
				if _, err := env.Workspace.Apply(ctx); err != nil {
					t.Fatal(err)
				}
			case "auto":
				if _, err := env.CloseWorkspace(ctx, true); err != nil {
					t.Fatal(err)
				}
			case "bundle":
				if _, err := env.CloseWorkspace(ctx, false); err != nil {
					t.Fatal(err)
				}
				paths, err := filepath.Glob(filepath.Join(env.Workspace.bundleDir, "*.json"))
				if err != nil || len(paths) != 1 {
					t.Fatalf("bundles: %v %v", paths, err)
				}
				ps, err := workspace.LoadPatchBundle(paths[0])
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(repo, "private")
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
				if _, err := workspace.ApplyPatchBundle(repo, ps, t.TempDir()); err == nil {
					t.Fatal("missed chmod after freeze")
				}
				if wsRead(t, path) != "initial" {
					t.Fatal("conflicting file overwritten")
				}
				if err := os.Chmod(path, 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := workspace.ApplyPatchBundle(repo, ps, t.TempDir()); err != nil {
					t.Fatal(err)
				}
			}
			check(repo, "edited")
		})
	}
}
