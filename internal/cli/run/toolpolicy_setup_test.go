package run

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

// writePolicySkill drops a minimal valid skill into dir so LoadSkills has
// something to advertise.
func writePolicySkill(t *testing.T, dir, name, description string) {
	t.Helper()
	body := "---\nname: " + name + "\ndescription: " + description + "\n---\nDo the thing."
	if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(body), 0o644); err != nil {
		t.Fatalf("write skill %s: %v", name, err)
	}
}

// setupToolNames runs SetupEnv with a policy and returns the resulting tool
// names. The provider is never contacted, so a stub model id is fine; --no-skills
// keeps the run independent of the machine's skills directory.
func setupToolNames(t *testing.T, policy ToolPolicy) []string {
	t.Helper()
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	t.Setenv("SPARROW_HOME", t.TempDir()) // isolate plugin/skill discovery
	env, err := SetupEnv("openrouter/free", "", "", "", "", false /*noTools*/, true /*noSkills*/, "", nil, false /*memEnabled*/, policy, "")
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	return names(env.Tools)
}

// contains reports whether name is in the set.
func contains(set []string, name string) bool {
	for _, n := range set {
		if n == name {
			return true
		}
	}
	return false
}

// TestSetupEnvAppliesAllowList confirms a whitelist narrows the advertised set.
// The `task` tool is expected to survive only when explicitly allowed.
func TestSetupEnvAppliesAllowList(t *testing.T) {
	got := setupToolNames(t, NewToolPolicy([]string{"read,grep"}, nil))
	want := []string{"read", "grep"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("tool set = %q, want exactly %q", got, want)
	}
}

// TestSetupEnvAppliesDenyList confirms a blacklist removes the named tools while
// leaving everything else — including the side-effect tools not named — in place.
func TestSetupEnvAppliesDenyList(t *testing.T) {
	got := setupToolNames(t, NewToolPolicy(nil, []string{"bash", "bash_output", "kill_bash"}))
	for _, denied := range []string{"bash", "bash_output", "kill_bash"} {
		if contains(got, denied) {
			t.Errorf("%q survived the deny list: %q", denied, got)
		}
	}
	for _, kept := range []string{"read", "write", "edit", "grep"} {
		if !contains(got, kept) {
			t.Errorf("%q was removed but was not denied: %q", kept, got)
		}
	}
}

// TestSetupEnvDenyWinsOverAllow is the fail-closed guarantee: a tool named on
// both sides is removed.
func TestSetupEnvDenyWinsOverAllow(t *testing.T) {
	got := setupToolNames(t, NewToolPolicy([]string{"read", "bash"}, []string{"bash"}))
	if contains(got, "bash") {
		t.Errorf("bash was on both lists and must be removed, got %q", got)
	}
	if !contains(got, "read") {
		t.Errorf("read was allowed and not denied, so it must survive, got %q", got)
	}
}

// TestSetupEnvUnconstrainedIsUnchanged is the zero-regression check: no policy
// means the full built-in set, including the side-effect tools, without the
// removed todo tool.
func TestSetupEnvUnconstrainedIsUnchanged(t *testing.T) {
	got := setupToolNames(t, ToolPolicy{})
	for _, want := range []string{"read", "write", "edit", "grep", "find", "bash", "webfetch", "websearch", "web_search", "task"} {
		if !contains(got, want) {
			t.Errorf("unconstrained run is missing %q: %q", want, got)
		}
	}
	if contains(got, "todo") {
		t.Errorf("unconstrained run must not expose removed todo tool: %q", got)
	}
}

// TestSetupEnvRejectsUnknownToolName confirms a typo aborts setup with a
// ToolPolicyError, which is what maps to exit code 2 rather than a run that
// silently ignores the boundary.
func TestSetupEnvRejectsUnknownToolName(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	t.Setenv("SPARROW_HOME", t.TempDir())
	_, err := SetupEnv("openrouter/free", "", "", "", "", false, true, "", nil, false, NewToolPolicy([]string{"raed"}, nil), "")
	if err == nil {
		t.Fatal("SetupEnv = nil error, want a failure for the misspelled tool name")
	}
	var policyErr *ToolPolicyError
	if !errors.As(err, &policyErr) {
		t.Fatalf("error type = %T, want *ToolPolicyError", err)
	}
}

// TestChildToolSetInheritsPolicy closes the sub-agent escape hatch: a child
// dispatched by the task tool must not regain a tool the parent's policy removed,
// or `--disallowed-tools bash` would be bypassable by delegating.
func TestChildToolSetInheritsPolicy(t *testing.T) {
	child := names(ChildToolSet("/tmp", NewToolPolicy(nil, []string{"bash"})))
	if contains(child, "bash") {
		t.Errorf("child regained the denied bash tool: %q", child)
	}
	if contains(child, "task") {
		t.Errorf("child must not contain task (nesting guard): %q", child)
	}
	if !contains(child, "read") {
		t.Errorf("child lost an un-denied tool: %q", child)
	}

	allowOnly := names(ChildToolSet("/tmp", NewToolPolicy([]string{"read"}, nil)))
	if strings.Join(allowOnly, ",") != "read" {
		t.Errorf("child under an allow list = %q, want exactly [read]", allowOnly)
	}

	// With no policy the child is the plain nesting-guarded builtin set.
	unconstrained := names(ChildToolSet("/tmp", ToolPolicy{}))
	if !contains(unconstrained, "bash") || contains(unconstrained, "task") {
		t.Errorf("unconstrained child set = %q, want builtins minus task", unconstrained)
	}
}

// TestSetupEnvSkillsGatedOnFilteredReadTool covers the ordering dependency: the
// <available_skills> block is advertised when either `read` or `bash` survives
// the policy (preferring read, falling back to bash instructions), and omitted
// only when neither is available.
func TestSetupEnvSkillsGatedOnFilteredReadTool(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	t.Setenv("SPARROW_HOME", t.TempDir())
	skillsDir := t.TempDir()
	t.Setenv("SPARROW_SKILLS_DIR", skillsDir)
	writePolicySkill(t, skillsDir, "weather", "get the weather")

	withRead, err := SetupEnv("openrouter/free", "", "", "", "", false, false, "", nil, false, ToolPolicy{}, "")
	if err != nil {
		t.Fatalf("SetupEnv (unconstrained): %v", err)
	}
	if !strings.Contains(withRead.SysPrompt, "<available_skills>") || !strings.Contains(withRead.SysPrompt, "Use the read tool to load a skill's file") {
		t.Fatal("unconstrained run must advertise skills with read tool instructions")
	}

	bashOnly, err := SetupEnv("openrouter/free", "", "", "", "", false, false, "", nil, false, NewToolPolicy([]string{"bash"}, nil), "")
	if err != nil {
		t.Fatalf("SetupEnv (bash only): %v", err)
	}
	if !strings.Contains(bashOnly.SysPrompt, "<available_skills>") || !strings.Contains(bashOnly.SysPrompt, "Use the bash tool") {
		t.Errorf("bash-only run must still advertise skills with bash instructions, got:\n%s", bashOnly.SysPrompt)
	}

	neither, err := SetupEnv("openrouter/free", "", "", "", "", false, false, "", nil, false, NewToolPolicy(nil, []string{"read", "bash"}), "")
	if err != nil {
		t.Fatalf("SetupEnv (read and bash denied): %v", err)
	}
	if strings.Contains(neither.SysPrompt, "available_skills") {
		t.Error("denying both read and bash must suppress <available_skills>")
	}
}

func TestSetupEnvPrunesDisabledToolGuides(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	t.Setenv("SPARROW_HOME", t.TempDir())

	full, err := SetupEnv("openrouter/free", "", "", "", "", false, true, "", nil, false, ToolPolicy{}, "")
	if err != nil {
		t.Fatalf("SetupEnv (full): %v", err)
	}
	if !strings.Contains(full.SysPrompt, "with the task tool") {
		t.Errorf("unconstrained prompt missing task guide:\n%s", full.SysPrompt)
	}
	if strings.Contains(strings.ToLower(full.SysPrompt), "todo tool") {
		t.Errorf("full prompt must not mention removed todo tool, got:\n%s", full.SysPrompt)
	}

	bashOnly, err := SetupEnv("openrouter/free", "", "", "", "", false, true, "", nil, false, NewToolPolicy([]string{"bash"}, nil), "")
	if err != nil {
		t.Fatalf("SetupEnv (bash only): %v", err)
	}
	for _, unwanted := range []string{"todo tool", "with the task tool"} {
		if strings.Contains(strings.ToLower(bashOnly.SysPrompt), unwanted) {
			t.Errorf("bash-only prompt must prune %q, got:\n%s", unwanted, bashOnly.SysPrompt)
		}
	}
}

func TestToolProfileSchemaFootprintMonotonic(t *testing.T) {
	base := BuiltinTools(t.TempDir(), false)
	type def struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Schema      json.RawMessage `json:"schema"`
	}
	measure := func(profile string) (count, size int) {
		allow, err := ResolveToolProfile(profile)
		if err != nil {
			t.Fatalf("ResolveToolProfile(%q): %v", profile, err)
		}
		tools := ApplyToolPolicy(base, NewToolPolicy(allow, nil))
		defs := make([]def, 0, len(tools))
		for _, tool := range tools {
			var compact bytes.Buffer
			if err := json.Compact(&compact, tool.Schema()); err != nil {
				t.Fatalf("compact schema for %s: %v", tool.Name(), err)
			}
			defs = append(defs, def{
				Name:        tool.Name(),
				Description: tool.Description(),
				Schema:      append(json.RawMessage(nil), compact.Bytes()...),
			})
		}
		raw, err := json.Marshal(defs)
		if err != nil {
			t.Fatalf("marshal defs for %s: %v", profile, err)
		}
		return len(tools), len(raw)
	}

	bashCount, bashBytes := measure("bash-only")
	minCount, minBytes := measure("minimal")
	codeCount, codeBytes := measure("coding")
	fullCount, fullBytes := measure("full")

	if !(bashCount == 1 && bashCount < minCount && minCount < codeCount && codeCount < fullCount) {
		t.Fatalf("expected tool counts bash-only(1) < minimal < coding < full, got %d < %d < %d < %d", bashCount, minCount, codeCount, fullCount)
	}
	if !(bashBytes < minBytes && minBytes < codeBytes && codeBytes < fullBytes) {
		t.Fatalf("expected schema bytes bash-only < minimal < coding < full, got %d < %d < %d < %d", bashBytes, minBytes, codeBytes, fullBytes)
	}
}

// captureStderr runs fn with os.Stderr redirected to a pipe and returns whatever
// was written. It is not safe under t.Parallel — these tests must stay serial.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	orig := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = orig }()
	fn()
	w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read captured stderr: %v", err)
	}
	return string(out)
}

// TestSetupEnvNoToolsWithPolicyWarns is the counterpart to the typo guarantee:
// under --no-tools the set is empty, so ValidateToolPolicy cannot flag a
// misspelled name. Rather than let the boundary silently vanish, SetupEnv must
// still succeed but print a warning that the policy is inert — otherwise a user
// combining --no-tools with a (possibly misspelled) --allowed-tools would
// believe a boundary is in force when none is.
func TestSetupEnvNoToolsWithPolicyWarns(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	t.Setenv("SPARROW_HOME", t.TempDir())

	var env Env
	var err error
	stderr := captureStderr(t, func() {
		// A deliberately misspelled name: with tools present this would abort with
		// exit code 2, but --no-tools skips validation, so it must not error.
		env, err = SetupEnv("openrouter/free", "", "", "", "", true /*noTools*/, true /*noSkills*/, "", nil, false, NewToolPolicy([]string{"raed"}, nil), "")
	})
	if err != nil {
		t.Fatalf("SetupEnv(--no-tools + policy) = %v, want nil (validation is skipped, not failed)", err)
	}
	if len(env.Tools) != 0 {
		t.Errorf("--no-tools must leave no tools, got %q", names(env.Tools))
	}
	if !strings.Contains(stderr, "--no-tools disables all tools") {
		t.Errorf("expected an inert-policy warning on stderr, got %q", stderr)
	}
}

func TestSetupEnvBashBackgroundRequiresControlTools(t *testing.T) {
	hasBGProp := func(t *testing.T, tool agentcore.AgentTool) bool {
		t.Helper()
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(tool.Schema(), &schema); err != nil {
			t.Fatalf("unmarshal bash schema: %v", err)
		}
		_, ok := schema.Properties["run_in_background"]
		return ok
	}
	findBash := func(t *testing.T, tools []agentcore.AgentTool) *agenttool.BashTool {
		t.Helper()
		for _, tl := range tools {
			if bt, ok := tl.(*agenttool.BashTool); ok {
				return bt
			}
		}
		t.Fatal("bash tool not found")
		return nil
	}

	setup := func(t *testing.T, policy ToolPolicy) Env {
		t.Helper()
		t.Setenv("OPENROUTER_API_KEY", "test-key")
		t.Setenv("SPARROW_HOME", t.TempDir())
		env, err := SetupEnv("openrouter/free", "", "", "", "", false, true, "", nil, false, policy, "")
		if err != nil {
			t.Fatalf("SetupEnv(%+v): %v", policy, err)
		}
		if env.BashJobs != nil {
			t.Cleanup(env.BashJobs.KillAll)
		}
		return env
	}

	for _, profile := range []string{"full", "coding"} {
		t.Run("enabled/"+profile, func(t *testing.T) {
			allow, err := ResolveToolProfile(profile)
			if err != nil {
				t.Fatalf("ResolveToolProfile(%q): %v", profile, err)
			}
			env := setup(t, NewToolPolicy(allow, nil))
			bt := findBash(t, env.Tools)
			if bt.DisableBackground || !hasBGProp(t, bt) || !strings.Contains(bt.Description(), "run_in_background") {
				t.Fatalf("%s profile should expose run_in_background: desc=%q disabled=%v", profile, bt.Description(), bt.DisableBackground)
			}
			if runtime.GOOS != "windows" {
				res, execErr := bt.Execute(context.Background(), "bg", json.RawMessage(`{"command":"sleep 10","run_in_background":true}`), nil)
				if execErr != nil || res.IsError {
					t.Fatalf("%s profile background start failed: err=%v res=%q", profile, execErr, agentcore.ContentToText(res.Content))
				}
			}
		})
	}

	disabledCases := []struct {
		name   string
		policy func(t *testing.T) ToolPolicy
	}{
		{"minimal", func(t *testing.T) ToolPolicy {
			allow, err := ResolveToolProfile("minimal")
			if err != nil {
				t.Fatal(err)
			}
			return NewToolPolicy(allow, nil)
		}},
		{"bash-only", func(t *testing.T) ToolPolicy {
			allow, err := ResolveToolProfile("bash-only")
			if err != nil {
				t.Fatal(err)
			}
			return NewToolPolicy(allow, nil)
		}},
		{"deny-bash_output", func(t *testing.T) ToolPolicy {
			return NewToolPolicy(nil, []string{"bash_output"})
		}},
		{"deny-kill_bash", func(t *testing.T) ToolPolicy {
			return NewToolPolicy(nil, []string{"kill_bash"})
		}},
	}
	for _, tc := range disabledCases {
		t.Run("disabled/"+tc.name, func(t *testing.T) {
			env := setup(t, tc.policy(t))
			bt := findBash(t, env.Tools)
			if !bt.DisableBackground {
				t.Fatalf("%s: expected DisableBackground=true", tc.name)
			}
			for _, tok := range []string{"run_in_background", "bash_output", "kill_bash"} {
				if strings.Contains(bt.Description(), tok) {
					t.Errorf("%s: Description() unexpectedly mentions %q: %q", tc.name, tok, bt.Description())
				}
			}
			if hasBGProp(t, bt) {
				t.Fatalf("%s: Schema() unexpectedly exposes run_in_background", tc.name)
			}
			res, execErr := bt.Execute(context.Background(), "bg", json.RawMessage(`{"command":"echo x","run_in_background":true}`), nil)
			if execErr != nil {
				t.Fatalf("%s: unexpected Go error: %v", tc.name, execErr)
			}
			if text := agentcore.ContentToText(res.Content); !res.IsError || !strings.Contains(text, "not available") {
				t.Fatalf("%s: expected error result rejecting run_in_background, got isError=%v text=%q", tc.name, res.IsError, text)
			}
			if env.BashJobs != nil && len(env.BashJobs.List()) != 0 {
				t.Fatalf("%s: expected no background jobs, got %d", tc.name, len(env.BashJobs.List()))
			}
			// Shared AllTools pool must not be mutated in place.
			origBash := findBash(t, env.AllTools)
			if origBash.DisableBackground {
				t.Fatalf("%s: Env.AllTools BashTool was mutated in place", tc.name)
			}
		})
	}

	t.Run("child-tool-set-deny-kill_bash", func(t *testing.T) {
		child := ChildToolSet(t.TempDir(), NewToolPolicy(nil, []string{"kill_bash"}))
		bt := findBash(t, child)
		if bt.Jobs != nil {
			t.Cleanup(bt.Jobs.KillAll)
		}
		if !bt.DisableBackground || hasBGProp(t, bt) {
			t.Fatalf("child bash should hide/disable run_in_background: disabled=%v desc=%q", bt.DisableBackground, bt.Description())
		}
		res, execErr := bt.Execute(context.Background(), "bg", json.RawMessage(`{"command":"echo x","run_in_background":true}`), nil)
		if execErr != nil || !res.IsError {
			t.Fatalf("child bash should reject run_in_background: err=%v res=%q", execErr, agentcore.ContentToText(res.Content))
		}
	})
}

func TestSetupEnvBashOnlyProfileDecouplesSwarmAndRewind(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	t.Setenv("SPARROW_HOME", t.TempDir())

	allow, err := ResolveToolProfile("bash-only")
	if err != nil {
		t.Fatal(err)
	}
	profilePol := NewToolPolicy(allow, nil)
	profilePol.FromProfile = true

	env, err := SetupEnv("openrouter/free", "", "", "", "", false, true, "", nil, false, profilePol, t.TempDir())
	if err != nil {
		t.Fatalf("SetupEnv(bash-only profile): %v", err)
	}
	if env.Swarm != nil {
		defer env.Swarm.Close()
	}
	if SnapshotRecorderFromTools(env.Tools) == nil {
		t.Fatal("expected SnapshotRecorderFromTools != nil under bash-only")
	}
	if SwarmFromTools(env.Tools) != nil {
		t.Fatal("swarm tool must not be advertised by default under bash-only")
	}
	if env.Swarm == nil {
		t.Fatal("env.Swarm must stay available for on-demand /swarm under tool_profile=bash-only")
	}
	updated, added := EnsureSwarmTool(env.Tools, env.Swarm)
	if !added || SwarmFromTools(updated) == nil {
		t.Fatal("EnsureSwarmTool failed to attach swarm tool on demand")
	}
	child := names(ChildToolSet(t.TempDir(), profilePol))
	if strings.Join(child, ",") != "bash" {
		t.Fatalf("bash-only swarm worker tools = %v, want [bash]", child)
	}

	// Explicit --allowed-tools (FromProfile=false) stays strictly fail-closed
	// and must not retain closed swarm tools in AllTools.
	explicitPol := NewToolPolicy([]string{"read"}, nil)
	env2, err := SetupEnv("openrouter/free", "", "", "", "", false, true, "", nil, false, explicitPol, t.TempDir())
	if err != nil {
		t.Fatalf("SetupEnv(explicit allowed-tools): %v", err)
	}
	if env2.Swarm != nil {
		t.Fatal("explicit --allowed-tools read must keep env.Swarm nil")
	}
	if SwarmFromTools(env2.AllTools) != nil {
		t.Fatal("closed swarm tool must be removed from AllTools under explicit --allowed-tools")
	}
}

func TestPlanModeToolsFallbackForBashOnly(t *testing.T) {
	dir := t.TempDir()
	profilePol := NewToolPolicy([]string{"bash"}, nil)
	profilePol.FromProfile = true
	bashOnly := ApplyToolPolicy(BuiltinTools(dir, false), profilePol)
	tools, reg := PlanModeTools(dir, bashOnly, profilePol)
	if reg == nil {
		t.Fatal("expected temporary read-only registry for bash-only Plan Mode")
	}
	got := names(tools)
	if strings.Join(got, ",") != "read,grep,find,git_inspect,ask_user" {
		t.Fatalf("bash-only Plan Mode tools = %v, want [read grep find git_inspect ask_user]", got)
	}

	// tool_profile=bash-only with explicit --disallowed-tools read omits read.
	denyReadPol := NewToolPolicy([]string{"bash"}, []string{"read"})
	denyReadPol.FromProfile = true
	denyTools, denyReg := PlanModeTools(dir, bashOnly, denyReadPol)
	if denyReg == nil || strings.Join(names(denyTools), ",") != "grep,find,git_inspect,ask_user" {
		t.Fatalf("bash-only + deny read Plan Mode tools = %v, want [grep find git_inspect ask_user]", names(denyTools))
	}

	// tool_profile=bash-only with explicit --disallowed-tools git_inspect omits git_inspect.
	denyGitPol := NewToolPolicy([]string{"bash"}, []string{"git_inspect"})
	denyGitPol.FromProfile = true
	denyGitTools, denyGitReg := PlanModeTools(dir, bashOnly, denyGitPol)
	if denyGitReg == nil || strings.Join(names(denyGitTools), ",") != "read,grep,find,ask_user" {
		t.Fatalf("bash-only + deny git_inspect Plan Mode tools = %v, want [read grep find ask_user]", names(denyGitTools))
	}

	// tool_profile=bash-only with explicit --disallowed-tools ask_user omits ask_user.
	denyAskPol := NewToolPolicy([]string{"bash"}, []string{"ask_user"})
	denyAskPol.FromProfile = true
	denyAskTools, denyAskReg := PlanModeTools(dir, bashOnly, denyAskPol)
	if denyAskReg == nil || strings.Join(names(denyAskTools), ",") != "read,grep,find,git_inspect" {
		t.Fatalf("bash-only + deny ask_user Plan Mode tools = %v, want [read grep find git_inspect]", names(denyAskTools))
	}

	// ChildToolSet must exclude ask_user (subagents cannot prompt the user directly).
	if contains(names(ChildToolSet(dir, ToolPolicy{})), "ask_user") {
		t.Fatal("ChildToolSet must exclude ask_user")
	}

	// Explicit --allowed-tools bash (FromProfile=false) must NOT widen in Plan Mode.
	explicitPol := NewToolPolicy([]string{"bash"}, nil)
	expTools, expReg := PlanModeTools(dir, bashOnly, explicitPol)
	if expReg != nil || len(expTools) != 0 {
		t.Fatalf("explicit --allowed-tools bash must not widen in Plan Mode, got reg=%v tools=%v", expReg, names(expTools))
	}

	// --no-tools stays empty (no widening).
	tEmpty, rEmpty := PlanModeTools(dir, nil, profilePol)
	if rEmpty != nil || len(tEmpty) != 0 {
		t.Fatalf("--no-tools Plan Mode must stay empty, got reg=%v tools=%v", rEmpty, tEmpty)
	}

	// Tool sets that already have read-only tools keep nil registry.
	full := BuiltinTools(dir, false)
	tFull, rFull := PlanModeTools(dir, full, ToolPolicy{})
	if rFull != nil {
		t.Fatal("expected nil registry when read-only tools already exist")
	}
	fullNames := names(tFull)
	if contains(fullNames, "bash") || contains(fullNames, "write") || contains(fullNames, "edit") || !contains(fullNames, "read") {
		t.Fatalf("unexpected Plan Mode filtered tools: %v", fullNames)
	}
}
