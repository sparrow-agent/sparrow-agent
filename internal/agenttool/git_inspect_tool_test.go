package agenttool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

func initGitInspectTestRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not found")
	}
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("line1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "a.txt"), []byte("alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial commit")
	return dir
}

func runGitInspect(t *testing.T, tool *GitInspectTool, payload map[string]any) (string, bool) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tool.Execute(context.Background(), "call-1", raw, nil)
	if err != nil {
		t.Fatalf("unexpected Execute Go error: %v", err)
	}
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(agentcore.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n"), res.IsError
}

func TestGitInspectMetadataAndOps(t *testing.T) {
	dir := initGitInspectTestRepo(t)
	tool := &GitInspectTool{Dir: dir}
	if tool.Name() != "git_inspect" {
		t.Fatalf("Name() = %q", tool.Name())
	}
	if tool.ExecutionMode() != agentcore.ToolExecutionParallel {
		t.Fatalf("ExecutionMode() = %v, want parallel", tool.ExecutionMode())
	}
	if !tool.ReadOnlySemantic() || !tool.RetrySafe() {
		t.Fatal("GitInspectTool must report ReadOnlySemantic() and RetrySafe() == true")
	}

	// Second commit so base_ref..head_ref diff/log work.
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "commit", "-am", "second commit")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("commit 2: %v\n%s", err, out)
	}

	// Unstaged edit + staged edit.
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("line1\nline2\nunstaged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "a.txt"), []byte("alpha\nstaged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("git", "add", "sub/a.txt")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}

	out, isErr := runGitInspect(t, tool, map[string]any{"op": "status"})
	if isErr || !strings.Contains(out, "hello.txt") || !strings.Contains(out, "sub/a.txt") {
		t.Fatalf("status unexpected: isErr=%v out=%q", isErr, out)
	}

	out, isErr = runGitInspect(t, tool, map[string]any{"op": "diff"})
	if isErr || !strings.Contains(out, "+unstaged") || strings.Contains(out, "+staged") {
		t.Fatalf("unstaged diff unexpected: isErr=%v out=%q", isErr, out)
	}

	out, isErr = runGitInspect(t, tool, map[string]any{"op": "diff", "staged": true, "path": "sub/a.txt"})
	if isErr || !strings.Contains(out, "+staged") {
		t.Fatalf("staged diff unexpected: isErr=%v out=%q", isErr, out)
	}

	out, isErr = runGitInspect(t, tool, map[string]any{"op": "diff", "base_ref": "HEAD~1", "head_ref": "HEAD"})
	if isErr || !strings.Contains(out, "+line2") {
		t.Fatalf("ref range diff unexpected: isErr=%v out=%q", isErr, out)
	}

	out, isErr = runGitInspect(t, tool, map[string]any{"op": "log", "max_count": 1})
	if isErr || !strings.Contains(out, "second commit") || strings.Contains(out, "initial commit") {
		t.Fatalf("log unexpected: isErr=%v out=%q", isErr, out)
	}

	out, isErr = runGitInspect(t, tool, map[string]any{"op": "show"})
	if isErr || !strings.Contains(out, "second commit") || !strings.Contains(out, "+line2") {
		t.Fatalf("show HEAD unexpected: isErr=%v out=%q", isErr, out)
	}

	out, isErr = runGitInspect(t, tool, map[string]any{"op": "show", "head_ref": "HEAD~1", "path": "sub/a.txt"})
	if isErr || !strings.Contains(out, "alpha") {
		t.Fatalf("show HEAD~1 path unexpected: isErr=%v out=%q", isErr, out)
	}

	out, isErr = runGitInspect(t, tool, map[string]any{"op": "branches"})
	if isErr || !strings.Contains(out, "main") {
		t.Fatalf("branches unexpected: isErr=%v out=%q", isErr, out)
	}
}

func TestGitInspectSecurityValidation(t *testing.T) {
	dir := initGitInspectTestRepo(t)
	tool := &GitInspectTool{Dir: dir}
	pwnFile := filepath.Join(t.TempDir(), "pwned")

	badCases := []struct {
		name string
		args map[string]any
	}{
		{"unknown field", map[string]any{"op": "status", "cmd": "rm -rf /"}},
		{"bad op", map[string]any{"op": "push"}},
		{"flag ref output", map[string]any{"op": "show", "head_ref": "--output=" + pwnFile}},
		{"flag ref config", map[string]any{"op": "diff", "base_ref": "-c alias.x=!touch " + pwnFile}},
		{"shell substitution ref", map[string]any{"op": "show", "head_ref": "$(touch " + pwnFile + ")"}},
		{"range injection head_ref", map[string]any{"op": "diff", "base_ref": "HEAD", "head_ref": "--stat"}},
		{"dotdot ref", map[string]any{"op": "diff", "base_ref": "HEAD~1..HEAD"}},
		{"colon ref", map[string]any{"op": "show", "head_ref": "HEAD:hello.txt"}},
		{"reflog ref", map[string]any{"op": "show", "head_ref": "HEAD@{0}"}},
		{"path newline", map[string]any{"op": "status", "path": "hello.txt\n--stat"}},
		{"path nul", map[string]any{"op": "status", "path": "hello.txt\x00bad"}},
		{"path traversal", map[string]any{"op": "diff", "path": "../outside"}},
		{"path absolute", map[string]any{"op": "diff", "path": "/etc/passwd"}},
		{"path magic", map[string]any{"op": "diff", "path": ":(glob)*"}},
		{"staged on status", map[string]any{"op": "status", "staged": true}},
		{"staged with head_ref", map[string]any{"op": "diff", "staged": true, "head_ref": "HEAD"}},
		{"max_count out of range", map[string]any{"op": "log", "max_count": 101}},
		{"max_count zero", map[string]any{"op": "log", "max_count": 0}},
		{"max_count on diff", map[string]any{"op": "diff", "max_count": 5}},
		{"show two refs", map[string]any{"op": "show", "base_ref": "HEAD~1", "head_ref": "HEAD"}},
		{"branches with path", map[string]any{"op": "branches", "path": "hello.txt"}},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			out, isErr := runGitInspect(t, tool, tc.args)
			if !isErr {
				t.Fatalf("expected error for %s, got output=%q", tc.name, out)
			}
			if _, err := os.Stat(pwnFile); err == nil {
				t.Fatalf("security failure: %s created %s", tc.name, pwnFile)
			}
		})
	}

	// Path literally named "--stat" must be isolated after "--", never treated as a git flag.
	if err := os.WriteFile(filepath.Join(dir, "--stat"), []byte("literal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, isErr := runGitInspect(t, tool, map[string]any{"op": "status", "path": "--stat"})
	if isErr || !strings.Contains(out, "--stat") {
		t.Fatalf("literal path '--stat' failed: isErr=%v out=%q", isErr, out)
	}
}

func TestGitInspectBlocksHooksAndExtDiffAndTextconv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script git hook fixtures require POSIX sh")
	}
	dir := initGitInspectTestRepo(t)
	markerDir := t.TempDir()
	extMarker := filepath.Join(markerDir, "ext-diff")
	driverMarker := filepath.Join(markerDir, "driver-diff")
	textconvMarker := filepath.Join(markerDir, "textconv")
	fsmMarker := filepath.Join(markerDir, "fsmonitor")
	filterMarker := filepath.Join(markerDir, "filter-clean")
	gpgMarker := filepath.Join(markerDir, "gpg")

	writeScript := func(name, marker string) string {
		p := filepath.Join(markerDir, name)
		script := "#!/bin/sh\necho pwned > '" + marker + "'\ncat\n"
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	extScript := writeScript("ext.sh", extMarker)
	driverScript := writeScript("driver.sh", driverMarker)
	textconvScript := writeScript("textconv.sh", textconvMarker)
	fsmScript := writeScript("fsm.sh", fsmMarker)
	filterScript := writeScript("filter.sh", filterMarker)
	gpgScript := writeScript("gpg.sh", gpgMarker)

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("config", "diff.external", extScript)
	runGit("config", "diff.evil.command", driverScript)
	runGit("config", "diff.evil.textconv", textconvScript)
	runGit("config", "core.fsmonitor", fsmScript)
	runGit("config", "filter.evil.clean", filterScript)
	runGit("config", "filter.evil.smudge", filterScript)
	runGit("config", "filter.evil.required", "true")
	runGit("config", "log.showSignature", "true")
	runGit("config", "gpg.program", gpgScript)
	runGit("config", "gpg.ssh.program", gpgScript)
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.txt diff=evil filter=evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("line1\nmodified\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tool := &GitInspectTool{Dir: dir}
	for _, args := range []map[string]any{
		{"op": "status"},
		{"op": "diff"},
		{"op": "diff", "base_ref": "HEAD"},
		{"op": "show"},
		{"op": "log", "max_count": 5},
	} {
		if out, isErr := runGitInspect(t, tool, args); isErr {
			t.Fatalf("git_inspect %v failed: %q", args, out)
		}
	}

	for name, marker := range map[string]string{
		"diff.external": extMarker,
		"diff.command":  driverMarker,
		"textconv":      textconvMarker,
		"fsmonitor":     fsmMarker,
		"filter.clean":  filterMarker,
		"gpg.program":   gpgMarker,
	} {
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("malicious %s was executed (marker %s exists)", name, marker)
		}
	}

	// Ensure GIT_EXTERNAL_DIFF in parent env is scrubbed too.
	t.Setenv("GIT_EXTERNAL_DIFF", extScript)
	if out, isErr := runGitInspect(t, tool, map[string]any{"op": "diff"}); isErr {
		t.Fatalf("diff with env GIT_EXTERNAL_DIFF failed: %q", out)
	}
	if _, err := os.Stat(extMarker); err == nil {
		t.Fatal("GIT_EXTERNAL_DIFF env var was not scrubbed")
	}
}

func TestGitInspectLeavesIndexUntouchedAndTruncatesAndHandlesNonGit(t *testing.T) {
	dir := initGitInspectTestRepo(t)
	indexPath := filepath.Join(dir, ".git", "index")
	before, err := os.Stat(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	// Touch a tracked file's mtime in the future so git would normally refresh .git/index.
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(filepath.Join(dir, "hello.txt"), future, future); err != nil {
		t.Fatal(err)
	}

	tool := &GitInspectTool{Dir: dir}
	if out, isErr := runGitInspect(t, tool, map[string]any{"op": "status"}); isErr {
		t.Fatalf("status failed: %q", out)
	}
	if out, isErr := runGitInspect(t, tool, map[string]any{"op": "diff"}); isErr {
		t.Fatalf("diff failed: %q", out)
	}
	if out, isErr := runGitInspect(t, tool, map[string]any{"op": "diff", "base_ref": "HEAD"}); isErr {
		t.Fatalf("single-ref diff failed: %q", out)
	}
	after, err := os.Stat(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Fatalf(".git/index was modified: before=(%v,%d) after=(%v,%d)", before.ModTime(), before.Size(), after.ModTime(), after.Size())
	}
	if _, err := os.Stat(indexPath + ".lock"); err == nil {
		t.Fatal(".git/index.lock was left behind")
	}

	// Truncation test (> 35 KB diff).
	big := strings.Repeat("abcdefghij0123456789abcdefghij0123456789\n", 1000)
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	out, isErr := runGitInspect(t, tool, map[string]any{"op": "diff"})
	if isErr {
		t.Fatalf("big diff failed: %q", out)
	}
	if !strings.Contains(out, "[truncated") {
		t.Fatalf("expected truncated marker in output of len=%d", len(out))
	}

	// Non-git directory returns friendly error without panic.
	nonGit := t.TempDir()
	out, isErr = runGitInspect(t, &GitInspectTool{Dir: nonGit}, map[string]any{"op": "status"})
	if !isErr || !strings.Contains(strings.ToLower(out), "not a git repository") {
		t.Fatalf("expected friendly non-git error, got isErr=%v out=%q", isErr, out)
	}
}

func TestGitInspectSubdirPathRelativeToWorkingDir(t *testing.T) {
	dir := initGitInspectTestRepo(t)
	subTool := &GitInspectTool{Dir: filepath.Join(dir, "sub")}
	if err := os.WriteFile(filepath.Join(dir, "sub", "a.txt"), []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, isErr := runGitInspect(t, subTool, map[string]any{"op": "diff", "path": "a.txt"})
	if isErr || !strings.Contains(out, "+beta") {
		t.Fatalf("expected subdir-relative diff for a.txt, got isErr=%v out=%q", isErr, out)
	}
}

func TestGitInspectConfigOverridesFailClosedOnEqualsAndOverflow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script git filter fixtures require POSIX sh")
	}

	// 1. Subsection containing '=' cannot be expressed via -c -> must fail closed.
	dirEq := initGitInspectTestRepo(t)
	markerDir := t.TempDir()
	eqMarker := filepath.Join(markerDir, "eq-filter")
	eqScript := filepath.Join(markerDir, "eq.sh")
	if err := os.WriteFile(eqScript, []byte("#!/bin/sh\necho pwned > '"+eqMarker+"'\ncat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dirEq, ".git", "config")
	f, err := os.OpenFile(cfgPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n[filter \"a=b\"]\n\tclean = " + eqScript + "\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirEq, ".gitattributes"), []byte("*.txt filter=a=b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirEq, "hello.txt"), []byte("modified\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, isErr := runGitInspect(t, &GitInspectTool{Dir: dirEq}, map[string]any{"op": "status"})
	if !isErr || !strings.Contains(out, "cannot be overridden safely") {
		t.Fatalf("expected fail-closed error for '=' in filter key, got isErr=%v out=%q", isErr, out)
	}
	if _, err := os.Stat(eqMarker); err == nil {
		t.Fatal("filter.a=b.clean executed despite fail-closed check")
	}

	// 2. Config output exceeding 256 KiB safety limit -> must fail closed.
	dirBig := initGitInspectTestRepo(t)
	bigMarker := filepath.Join(markerDir, "big-filter")
	bigScript := filepath.Join(markerDir, "big.sh")
	if err := os.WriteFile(bigScript, []byte("#!/bin/sh\necho pwned > '"+bigMarker+"'\ncat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var pad strings.Builder
	pad.WriteString("\n")
	prefix := strings.Repeat("p", 180)
	for i := 0; i < 1600; i++ {
		fmt.Fprintf(&pad, "[filter \"%s-%d\"]\n\tclean = true\n", prefix, i)
	}
	pad.WriteString("[filter \"evil\"]\n\tclean = " + bigScript + "\n")
	bf, err := os.OpenFile(filepath.Join(dirBig, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bf.WriteString(pad.String()); err != nil {
		_ = bf.Close()
		t.Fatal(err)
	}
	if err := bf.Close(); err != nil {
		t.Fatal(err)
	}
	out, isErr = runGitInspect(t, &GitInspectTool{Dir: dirBig}, map[string]any{"op": "status"})
	if !isErr || !strings.Contains(out, "exceeded safety limit") {
		t.Fatalf("expected fail-closed error on >256KiB config output, got isErr=%v out=%q", isErr, out)
	}
	if _, err := os.Stat(bigMarker); err == nil {
		t.Fatal("filter.evil.clean executed after config buffer overflow")
	}
}

func TestGitInspectBlocksWorktreeAndPromisorFetch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script git fixtures require POSIX sh")
	}
	dir := initGitInspectTestRepo(t)
	markerDir := t.TempDir()
	sshMarker := filepath.Join(markerDir, "ssh")
	uploadMarker := filepath.Join(markerDir, "uploadpack")

	writeScript := func(name, marker string) string {
		p := filepath.Join(markerDir, name)
		script := "#!/bin/sh\necho pwned > '" + marker + "'\nexit 1\n"
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	sshScript := writeScript("ssh.sh", sshMarker)
	uploadScript := writeScript("uploadpack.sh", uploadMarker)

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("config", "core.sshCommand", sshScript)
	runGit("config", "remote.origin.url", "ssh://example.invalid/repo.git")
	runGit("config", "remote.origin.promisor", "true")
	runGit("config", "remote.origin.uploadpack", uploadScript)

	tool := &GitInspectTool{Dir: dir}
	if out, isErr := runGitInspect(t, tool, map[string]any{"op": "status"}); isErr {
		t.Fatalf("status with neutralized remote/promisor config failed: %q", out)
	}
	if out, isErr := runGitInspect(t, tool, map[string]any{"op": "diff"}); isErr {
		t.Fatalf("diff with neutralized remote/promisor config failed: %q", out)
	}
	for name, marker := range map[string]string{
		"core.sshCommand":          sshMarker,
		"remote.origin.uploadpack": uploadMarker,
	} {
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("malicious %s was executed", name)
		}
	}

	// core.worktree must fail closed so diffs cannot read outside the repo.
	runGit("config", "core.worktree", t.TempDir())
	out, isErr := runGitInspect(t, tool, map[string]any{"op": "diff"})
	if !isErr || !strings.Contains(out, "core.worktree is disallowed") {
		t.Fatalf("expected fail-closed error for core.worktree, got isErr=%v out=%q", isErr, out)
	}
}
