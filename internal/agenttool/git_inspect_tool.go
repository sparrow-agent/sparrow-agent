package agenttool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/procgroup"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

const (
	gitInspectDefaultTimeout   = 20 * time.Second
	gitInspectDefaultMaxOutput = bashMaxOutputBytes
	gitInspectDefaultLogCount  = 20
	gitInspectMaxLogCount      = 100
	gitInspectMaxRefLen        = 256
	gitInspectHardCaptureCap   = 2 << 20 // 2 MiB hard read cap before truncateToBudget
)

var gitInspectSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"op": {
			"type": "string",
			"enum": ["status", "diff", "log", "show", "branches"],
			"description": "Read-only git operation to run"
		},
		"staged": {
			"type": "boolean",
			"description": "For op=diff only: inspect staged (--cached) changes"
		},
		"path": {
			"type": "string",
			"description": "Optional file or directory path relative to the current working directory"
		},
		"base_ref": {
			"type": "string",
			"description": "Optional base ref or commit (e.g. origin/main)"
		},
		"head_ref": {
			"type": "string",
			"description": "Optional target ref or commit"
		},
		"max_count": {
			"type": "integer",
			"minimum": 1,
			"maximum": 100,
			"description": "For op=log only: maximum number of commits to show (default 20)"
		}
	},
	"required": ["op"],
	"additionalProperties": false
}`)

// GitInspectTool runs strictly allowlisted, side-effect-free git inspection
// commands without invoking a shell. It is safe in Plan mode.
type GitInspectTool struct {
	// Dir is the working directory for git commands. Empty uses the process CWD.
	Dir string
	// Timeout caps command duration. Zero defaults to 20s.
	Timeout time.Duration
	// MaxOutputBytes caps returned output bytes. Zero defaults to 30_000.
	MaxOutputBytes int
}

type gitInspectArgs struct {
	Op       string `json:"op"`
	Staged   bool   `json:"staged,omitempty"`
	Path     string `json:"path,omitempty"`
	BaseRef  string `json:"base_ref,omitempty"`
	HeadRef  string `json:"head_ref,omitempty"`
	MaxCount *int   `json:"max_count,omitempty"`
}

// Name implements agentcore.AgentTool.
func (t *GitInspectTool) Name() string { return "git_inspect" }

// Description implements agentcore.AgentTool.
func (t *GitInspectTool) Description() string {
	return "Run read-only git inspection (status, diff, log, show, branches) with strict argument allowlisting and no shell execution. Safe in Plan mode. Supports optional staged (diff only), path, base_ref, head_ref, and max_count (log only, 1-100)."
}

// ExecutionMode implements agentcore.AgentTool. Read-only inspection runs in parallel.
func (t *GitInspectTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}

// ReadOnlySemantic marks git_inspect as free of filesystem/repository side effects.
func (t *GitInspectTool) ReadOnlySemantic() bool { return true }

// RetrySafe marks git_inspect as safe to retry after transient errors.
func (t *GitInspectTool) RetrySafe() bool { return true }

// Schema implements agentcore.AgentTool.
func (t *GitInspectTool) Schema() json.RawMessage { return gitInspectSchema }

// Execute implements agentcore.AgentTool.
func (t *GitInspectTool) Execute(ctx context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	a, err := decodeGitInspectArgs(args)
	if err != nil {
		return errorResult("git_inspect: " + err.Error()), nil
	}
	gitArgs, err := buildGitInspectArgs(a)
	if err != nil {
		return errorResult("git_inspect: " + err.Error()), nil
	}

	timeout := t.Timeout
	if timeout <= 0 {
		timeout = gitInspectDefaultTimeout
	}
	maxBytes := t.MaxOutputBytes
	if maxBytes <= 0 {
		maxBytes = gitInspectDefaultMaxOutput
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	env := scrubbedGitEnv(os.Environ())
	dynamicOverrides, cfgErr := dynamicGitConfigOverrides(runCtx, t.Dir, env)
	if cfgErr != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return errorResult(fmt.Sprintf("git_inspect: timed out after %s", timeout)), nil
		}
		if ctx.Err() != nil {
			return errorResult(fmt.Sprintf("git_inspect: canceled: %v", ctx.Err())), nil
		}
		return errorResult("git_inspect: " + cfgErr.Error()), nil
	}
	if len(dynamicOverrides) > 0 {
		// Insert dynamic -c overrides immediately before the subcommand so
		// local/global/included filter, diff driver, and gpg keys are neutralized.
		fullArgs := make([]string, 0, len(dynamicOverrides)+len(gitArgs))
		fullArgs = append(fullArgs, gitArgs[:2]...)
		fullArgs = append(fullArgs, dynamicOverrides...)
		fullArgs = append(fullArgs, gitArgs[2:]...)
		gitArgs = fullArgs
	}

	cmd := exec.CommandContext(runCtx, "git", gitArgs...)
	if t.Dir != "" {
		cmd.Dir = t.Dir
	}
	cmd.Env = env
	procgroup.Configure(cmd)

	capBuf := &cappedBuffer{limit: gitInspectHardCaptureCap}
	cmd.Stdout = capBuf
	cmd.Stderr = capBuf

	runErr := cmd.Run()
	out := capBuf.buf.String()

	if runErr != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return errorResult(fmt.Sprintf("git_inspect: timed out after %s", timeout)), nil
		}
		if ctx.Err() != nil {
			return errorResult(fmt.Sprintf("git_inspect: canceled: %v", ctx.Err())), nil
		}
		lower := strings.ToLower(out)
		if strings.Contains(lower, "not a git repository") {
			return errorResult("git_inspect: directory is not a git repository"), nil
		}
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = runErr.Error()
		}
		return errorResult("git_inspect: " + truncateToBudget(msg, maxBytes)), nil
	}

	if strings.TrimSpace(out) == "" {
		return textResult("(no output)"), nil
	}
	result := truncateToBudget(out, maxBytes)
	if capBuf.overflow && !strings.Contains(result, "[truncated") {
		result += fmt.Sprintf("\n[truncated after %d bytes capture limit]", capBuf.limit)
	}
	return textResult(result), nil
}

func decodeGitInspectArgs(raw json.RawMessage) (gitInspectArgs, error) {
	var a gitInspectArgs
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return a, errors.New("missing JSON arguments")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return a, fmt.Errorf("invalid arguments: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return a, errors.New("invalid arguments: unexpected trailing data")
	}
	return a, nil
}

func buildGitInspectArgs(a gitInspectArgs) ([]string, error) {
	op := strings.TrimSpace(a.Op)
	switch op {
	case "status", "diff", "log", "show", "branches":
	default:
		return nil, fmt.Errorf("unsupported op %q (want status|diff|log|show|branches)", a.Op)
	}

	baseRef, err := validateGitRef(a.BaseRef)
	if err != nil {
		return nil, fmt.Errorf("invalid base_ref: %w", err)
	}
	headRef, err := validateGitRef(a.HeadRef)
	if err != nil {
		return nil, fmt.Errorf("invalid head_ref: %w", err)
	}
	relPath, err := validateGitPath(a.Path)
	if err != nil {
		return nil, fmt.Errorf("invalid path: %w", err)
	}

	if a.Staged && op != "diff" {
		return nil, errors.New("staged is only supported for op=diff")
	}
	if a.Staged && headRef != "" {
		return nil, errors.New("staged cannot be combined with head_ref")
	}
	if a.MaxCount != nil {
		if op != "log" {
			return nil, errors.New("max_count is only supported for op=log")
		}
		if *a.MaxCount < 1 || *a.MaxCount > gitInspectMaxLogCount {
			return nil, fmt.Errorf("max_count must be between 1 and %d", gitInspectMaxLogCount)
		}
	}

	args := []string{
		"--no-pager",
		"--no-optional-locks",
		"--literal-pathspecs",
		"-c", "core.pager=cat",
		"-c", "core.editor=true",
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=",
		"-c", "core.askPass=true",
		"-c", "core.attributesFile=",
		"-c", "diff.external=",
		"-c", "interactive.diffFilter=",
		"-c", "pager.diff=cat",
		"-c", "pager.log=cat",
		"-c", "pager.show=cat",
		"-c", "pager.branch=cat",
		"-c", "pager.status=cat",
		"-c", "protocol.allow=never",
		"-c", "protocol.ext.allow=never",
		"-c", "core.sshCommand=false",
		"-c", "core.gitProxy=false",
		"-c", "core.alternateRefsCommand=",
		"-c", "credential.helper=",
		"-c", "log.showSignature=false",
		"-c", "gpg.program=true",
		"-c", "gpg.openpgp.program=true",
		"-c", "gpg.x509.program=true",
		"-c", "gpg.ssh.program=true",
	}

	switch op {
	case "status":
		if baseRef != "" || headRef != "" {
			return nil, errors.New("base_ref and head_ref are not supported for op=status")
		}
		args = append(args, "status", "--short", "--branch", "--untracked-files=normal")
		if relPath != "" {
			args = append(args, "--", relPath)
		}
	case "diff":
		switch {
		case a.Staged:
			args = append(args, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--cached")
			args = appendGitRefRange(args, baseRef, headRef)
		case baseRef != "" && headRef != "":
			args = append(args, "diff", "--no-ext-diff", "--no-textconv", "--no-color")
			args = appendGitRefRange(args, baseRef, headRef)
		case baseRef != "" || headRef != "":
			// Use plumbing diff-index so Git never refreshes/rewrites .git/index.
			ref := baseRef
			if ref == "" {
				ref = headRef
			}
			args = append(args, "diff-index", "-p", "-M", "--no-ext-diff", "--no-textconv", "--no-color", ref)
		default:
			// Use plumbing diff-files so Git never refreshes/rewrites .git/index.
			args = append(args, "diff-files", "-p", "-M", "--no-ext-diff", "--no-textconv", "--no-color")
		}
		if relPath != "" {
			args = append(args, "--", relPath)
		}
	case "log":
		count := gitInspectDefaultLogCount
		if a.MaxCount != nil {
			count = *a.MaxCount
		}
		args = append(args, "log", "--oneline", "--decorate", "--no-color", "--no-ext-diff", "--no-textconv", "--no-show-signature", "-n", strconv.Itoa(count))
		args = appendGitRefRange(args, baseRef, headRef)
		if relPath != "" {
			args = append(args, "--", relPath)
		}
	case "show":
		if baseRef != "" && headRef != "" {
			return nil, errors.New("op=show accepts at most one of base_ref or head_ref")
		}
		ref := "HEAD"
		if headRef != "" {
			ref = headRef
		} else if baseRef != "" {
			ref = baseRef
		}
		args = append(args, "show", "--stat", "--patch", "--format=medium", "--no-color", "--no-ext-diff", "--no-textconv", "--no-show-signature", ref)
		if relPath != "" {
			args = append(args, "--", relPath)
		}
	case "branches":
		if baseRef != "" || headRef != "" {
			return nil, errors.New("base_ref and head_ref are not supported for op=branches")
		}
		if relPath != "" {
			return nil, errors.New("path is not supported for op=branches")
		}
		args = append(args, "branch", "--list", "-vv", "--no-color")
	}

	return args, nil
}

func appendGitRefRange(args []string, baseRef, headRef string) []string {
	switch {
	case baseRef != "" && headRef != "":
		return append(args, baseRef+".."+headRef)
	case baseRef != "":
		return append(args, baseRef)
	case headRef != "":
		return append(args, headRef)
	default:
		return args
	}
}

func validateGitRef(raw string) (string, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return "", nil
	}
	if len(ref) > gitInspectMaxRefLen {
		return "", fmt.Errorf("exceeds %d characters", gitInspectMaxRefLen)
	}
	if strings.HasPrefix(ref, "-") {
		return "", errors.New("must not start with '-'")
	}
	if strings.Contains(ref, "..") {
		return "", errors.New("must not contain '..'")
	}
	if strings.Contains(ref, ":") {
		return "", errors.New("must not contain ':'")
	}
	if strings.Contains(ref, "@{") {
		return "", errors.New("must not contain '@{'")
	}
	for _, r := range ref {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return "", errors.New("must not contain whitespace or control characters")
		}
	}
	return ref, nil
}

func validateGitPath(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", errors.New("must not contain NUL or newline characters")
	}
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("must not be whitespace-only")
	}
	if filepath.IsAbs(raw) || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, `\`) {
		return "", errors.New("must be relative to the current working directory")
	}
	if len(raw) >= 2 && raw[1] == ':' {
		return "", errors.New("must not include a drive prefix")
	}
	if strings.HasPrefix(raw, ":") {
		return "", errors.New("must not start with ':' (git pathspec magic is disallowed)")
	}
	slashPath := strings.ReplaceAll(raw, `\`, "/")
	cleaned := path.Clean(slashPath)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", errors.New("must not traverse outside the current working directory")
	}
	return raw, nil
}

// dynamicGitConfigOverrides inspects effective git config (including
// include.path files) via the pure-read `git config -z` subcommand and returns
// `-c` overrides neutralizing filter.<name>.{clean,smudge,process,required},
// diff.<name>.{command,textconv}, gpg.{,*.}program, and
// remote.<name>.{uploadpack,receivepack,proxy,promisor}. It also fails closed
// when core.worktree is set (preventing diffs from reading outside the repo),
// when output overflows, or when a hazardous key cannot be safely expressed
// via `-c`.
func dynamicGitConfigOverrides(ctx context.Context, dir string, env []string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git",
		"--no-pager",
		"--no-optional-locks",
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=",
		"-c", "protocol.allow=never",
		"-c", "core.sshCommand=false",
		"-c", "core.gitProxy=false",
		"config",
		"--includes",
		"-z",
		"--name-only",
		"--get-regexp", `^(filter|diff|gpg|remote)\.|^core\.worktree$`,
	)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = env
	procgroup.Configure(cmd)

	stdoutBuf := &cappedBuffer{limit: 256 << 10}
	stderrBuf := &cappedBuffer{limit: 4 << 10}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			// Exit code 1 means no keys matched the regexp.
			return nil, nil
		}
		errOut := stderrBuf.buf.String()
		if strings.Contains(strings.ToLower(errOut), "not a git repository") {
			// Defer to main command for the consistent friendly error.
			return nil, nil
		}
		// Any other failure reading config fails closed so a malicious
		// filter/diff/gpg key can never slip past unneutralized.
		msg := strings.TrimSpace(errOut)
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("failed to inspect git config safely: %s", truncateToBudget(msg, 1024))
	}
	if stdoutBuf.overflow {
		return nil, errors.New("git config output exceeded safety limit; refusing to run without neutralizing all filter/diff/gpg/remote keys")
	}

	seen := make(map[string]struct{})
	var overrides []string
	for _, key := range strings.Split(stdoutBuf.buf.String(), "\x00") {
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		lower := strings.ToLower(key)
		var overrideVal string
		switch {
		case lower == "core.worktree":
			return nil, errors.New("core.worktree is disallowed in git_inspect")
		case strings.HasPrefix(lower, "filter.") && (strings.HasSuffix(lower, ".clean") || strings.HasSuffix(lower, ".smudge") || strings.HasSuffix(lower, ".process")):
			overrideVal = ""
		case strings.HasPrefix(lower, "filter.") && strings.HasSuffix(lower, ".required"):
			overrideVal = "false"
		case strings.HasPrefix(lower, "diff.") && (strings.HasSuffix(lower, ".command") || strings.HasSuffix(lower, ".textconv")):
			overrideVal = ""
		case lower == "gpg.program" || (strings.HasPrefix(lower, "gpg.") && strings.HasSuffix(lower, ".program")):
			overrideVal = "true"
		case strings.HasPrefix(lower, "remote.") && (strings.HasSuffix(lower, ".uploadpack") || strings.HasSuffix(lower, ".receivepack")):
			overrideVal = "false"
		case strings.HasPrefix(lower, "remote.") && strings.HasSuffix(lower, ".proxy"):
			overrideVal = ""
		case strings.HasPrefix(lower, "remote.") && strings.HasSuffix(lower, ".promisor"):
			overrideVal = "false"
		default:
			continue
		}
		// Git's `-c key=value` syntax splits on the first '=' and cannot safely
		// express hazardous keys containing '=' or newlines. Fail closed instead
		// of skipping them.
		if strings.ContainsAny(key, "=\r\n") {
			return nil, fmt.Errorf("unsafe git config key %q cannot be overridden safely", key)
		}
		overrides = append(overrides, "-c", key+"="+overrideVal)
	}
	return overrides, nil
}

var strippedGitEnvKeys = map[string]struct{}{
	"GIT_EXTERNAL_DIFF":     {},
	"GIT_DIFF_OPTS":         {},
	"GIT_PAGER":             {},
	"PAGER":                 {},
	"GIT_EDITOR":            {},
	"EDITOR":                {},
	"VISUAL":                {},
	"GIT_ASKPASS":           {},
	"SSH_ASKPASS":           {},
	"GIT_TERMINAL_PROMPT":   {},
	"GIT_OPTIONAL_LOCKS":    {},
	"GIT_SSH":               {},
	"GIT_SSH_COMMAND":       {},
	"GIT_PROXY_COMMAND":     {},
	"GIT_NO_LAZY_FETCH":     {},
	"GIT_WORK_TREE":         {},
	"GIT_CONFIG":            {},
	"GIT_CONFIG_PARAMETERS": {},
	"GIT_CONFIG_COUNT":      {},
	"GIT_CONFIG_GLOBAL":     {},
	"GIT_CONFIG_SYSTEM":     {},
	"GIT_CONFIG_NOSYSTEM":   {},
}

func scrubbedGitEnv(parent []string) []string {
	base := provider.ScrubEnv(parent, nil)
	out := make([]string, 0, len(base)+8)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, drop := strippedGitEnvKeys[strings.ToUpper(k)]; drop {
			continue
		}
		out = append(out, entry)
	}
	out = append(out,
		"GIT_PAGER=cat",
		"PAGER=cat",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=true",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_EXTERNAL_DIFF=",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_SSH_COMMAND=false",
		"GIT_PROXY_COMMAND=false",
	)
	return out
}

type cappedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	remaining := c.limit - c.buf.Len()
	if remaining <= 0 {
		c.overflow = true
		return origLen, nil
	}
	if len(p) > remaining {
		c.buf.Write(p[:remaining])
		c.overflow = true
		return origLen, nil
	}
	c.buf.Write(p)
	return origLen, nil
}
