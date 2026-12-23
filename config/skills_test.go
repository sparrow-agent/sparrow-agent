package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestListSkills_ReadOnlyBuiltinsAndLoadBody(t *testing.T) {
	home := t.TempDir()
	skillsDir := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("SPARROW_SKILLS_DIR", skillsDir)

	skills, warns := ListSkills(ListSkillsOptions{IncludeDisabled: true})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %+v", warns)
	}
	if len(skills) == 0 {
		t.Fatal("expected embedded built-in skills even when BootstrapBuiltins=false")
	}

	// Verify zero disk writes when BootstrapBuiltins is false.
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		t.Fatalf("ReadDir skillsDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected read-only discovery not to write to disk, found %d entries", len(entries))
	}
	if _, err := os.Stat(filepath.Join(home, "builtin-skills.json")); !os.IsNotExist(err) {
		t.Fatalf("expected no builtin-skills.json state file, stat err=%v", err)
	}

	var prd SkillSummary
	for _, s := range skills {
		if s.Name == "prd" {
			prd = s
			break
		}
	}
	if prd.Name == "" || prd.Scope != ScopeBuiltin || !strings.HasPrefix(prd.Path, "builtin://") {
		t.Fatalf("expected builtin prd skill with builtin:// path, got %+v", prd)
	}

	detail, err := LoadSkillBody(prd.Path)
	if err != nil {
		t.Fatalf("LoadSkillBody(%q): %v", prd.Path, err)
	}
	if detail.Scope != ScopeBuiltin || detail.Name != "prd" || strings.TrimSpace(detail.Body) == "" {
		t.Fatalf("unexpected builtin SkillDetail: %+v (body len=%d)", detail.SkillSummary, len(detail.Body))
	}
}

func TestListSkills_PrecedenceWarningsAndLargeBody(t *testing.T) {
	home := t.TempDir()
	userSkills := t.TempDir()
	projectDir := t.TempDir()
	extraDir := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("SPARROW_SKILLS_DIR", userSkills)

	// User overrides built-in "prd": must NOT emit a warning.
	writeSkillFile(t, filepath.Join(userSkills, "prd", "SKILL.md"), "---\nname: prd\ndescription: user prd\n---\nuser prd body")

	// Project overrides user skill "alpha": MUST emit a warning.
	bigBody := strings.Repeat("Z", 1024*1024+64)
	writeSkillFile(t, filepath.Join(projectDir, ".sparrow", "skills", "alpha", "SKILL.md"), "---\nname: alpha\ndescription: project alpha\n---\n"+bigBody)
	writeSkillFile(t, filepath.Join(userSkills, "alpha", "SKILL.md"), "---\nname: alpha\ndescription: user alpha\n---\nuser alpha body")

	// Extra dir skill with disable-model-invocation: true.
	writeSkillFile(t, filepath.Join(extraDir, "hidden.md"), "---\nname: hidden\ndescription: hidden skill\ndisable-model-invocation: true\n---\nhidden body")

	// Without IncludeDisabled.
	filtered, warns := ListSkills(ListSkillsOptions{
		WorkingDir: projectDir,
		ExtraDirs:  []string{extraDir},
	})
	byName := make(map[string]SkillSummary, len(filtered))
	for _, s := range filtered {
		byName[s.Name] = s
	}
	if byName["prd"].Scope != ScopeUser || byName["prd"].Description != "user prd" {
		t.Fatalf("expected user prd to override builtin, got %+v", byName["prd"])
	}
	if byName["alpha"].Scope != ScopeProject || byName["alpha"].Description != "project alpha" {
		t.Fatalf("expected project alpha to override user, got %+v", byName["alpha"])
	}
	if _, found := byName["hidden"]; found {
		t.Fatal("expected hidden skill to be excluded when IncludeDisabled=false")
	}

	// Exactly one conflict warning: alpha (user shadowed by project), NOT prd (builtin).
	var alphaWarn, prdWarn bool
	for _, w := range warns {
		if strings.Contains(w.Reason, `"alpha"`) && strings.Contains(w.Reason, "shadowed") {
			alphaWarn = true
		}
		if strings.Contains(w.Reason, `"prd"`) {
			prdWarn = true
		}
	}
	if !alphaWarn {
		t.Fatalf("expected shadow warning for non-builtin alpha, got %+v", warns)
	}
	if prdWarn {
		t.Fatalf("must NOT warn when overriding builtin prd, got %+v", warns)
	}

	// LoadSkillBody returns the full >1 MiB body on demand.
	detail, err := LoadSkillBody(byName["alpha"].Path)
	if err != nil {
		t.Fatalf("LoadSkillBody(alpha): %v", err)
	}
	if detail.Scope != ScopeProject || len(detail.Body) != len(bigBody) {
		t.Fatalf("unexpected alpha detail: scope=%s bodyLen=%d want=%d", detail.Scope, len(detail.Body), len(bigBody))
	}

	// With IncludeDisabled=true, hidden appears.
	all, _ := ListSkills(ListSkillsOptions{
		WorkingDir:      projectDir,
		ExtraDirs:       []string{extraDir},
		IncludeDisabled: true,
	})
	foundHidden := false
	for _, s := range all {
		if s.Name == "hidden" && s.DisableModelInvocation {
			foundHidden = true
		}
	}
	if !foundHidden {
		t.Fatal("expected hidden skill when IncludeDisabled=true")
	}
}

func TestListSkills_BootstrapBuiltins(t *testing.T) {
	home := t.TempDir()
	skillsDir := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("SPARROW_SKILLS_DIR", skillsDir)

	skills, _ := ListSkills(ListSkillsOptions{BootstrapBuiltins: true})
	if len(skills) == 0 {
		t.Fatal("expected skills after bootstrap")
	}
	if _, err := os.Stat(filepath.Join(home, "builtin-skills.json")); err != nil {
		t.Fatalf("expected builtin-skills.json after BootstrapBuiltins=true: %v", err)
	}
	if _, err := os.Stat(filepath.Join(skillsDir, "prd", "SKILL.md")); err != nil {
		t.Fatalf("expected prd/SKILL.md on disk after BootstrapBuiltins=true: %v", err)
	}
}

func writeSkillFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
