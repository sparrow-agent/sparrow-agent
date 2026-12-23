package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestListTemplates_TierPrecedenceAndShadowed(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	pkgDir := t.TempDir()
	settingsDir := t.TempDir()
	t.Setenv("SPARROW_HOME", home)

	// Same-name "deploy" across all four tiers: project must win.
	writeSkillFile(t, filepath.Join(project, ".sparrow", "prompts", "deploy.md"), "---\ndescription: project deploy\nargument-hint: <env>\n---\nDeploy $1")
	writeSkillFile(t, filepath.Join(home, "commands", "deploy.md"), "---\ndescription: legacy deploy\n---\nLegacy")
	writeSkillFile(t, filepath.Join(home, "prompts", "deploy.md"), "---\ndescription: global deploy\n---\nGlobal")
	writeSkillFile(t, filepath.Join(pkgDir, "deploy.md"), "---\ndescription: package deploy\n---\nPackage")
	writeSkillFile(t, filepath.Join(settingsDir, "deploy.md"), "---\ndescription: settings deploy\n---\nSettings")

	// Global commands/ vs prompts/ same-tier override must NOT emit Shadowed.
	writeSkillFile(t, filepath.Join(home, "commands", "legacy-dup.md"), "From commands")
	writeSkillFile(t, filepath.Join(home, "prompts", "legacy-dup.md"), "From prompts")

	// Missing explicit settings path must emit a warning.
	missing := filepath.Join(settingsDir, "missing.md")

	res := ListTemplates(ListTemplatesOptions{
		WorkingDir:    project,
		PackageDirs:   []string{pkgDir},
		SettingsPaths: []string{settingsDir, missing},
	})

	byName := make(map[string]TemplateSummary, len(res.Templates))
	for _, tpl := range res.Templates {
		byName[tpl.Name] = tpl
	}
	if byName["deploy"].Tier != "project" || byName["deploy"].Scope != ScopeProject || byName["deploy"].ArgumentHint != "<env>" {
		t.Fatalf("unexpected winning deploy template: %+v", byName["deploy"])
	}
	if byName["legacy-dup"].Tier != "global" || byName["legacy-dup"].Description != "From prompts" {
		t.Fatalf("expected prompts/ to override commands/ in global tier, got %+v", byName["legacy-dup"])
	}

	shadowedTiers := make(map[string]bool)
	for _, sh := range res.Shadowed {
		if sh.Name == "legacy-dup" {
			t.Fatalf("same-tier global override must not be shadowed: %+v", sh)
		}
		if sh.Name == "deploy" {
			shadowedTiers[sh.Tier] = true
		}
	}
	for _, tier := range []string{"settings", "package", "global"} {
		if !shadowedTiers[tier] {
			t.Errorf("expected shadowed entry for tier %q, got %+v", tier, res.Shadowed)
		}
	}

	foundMissingWarn := false
	for _, w := range res.Warnings {
		if w.Path == missing {
			foundMissingWarn = true
		}
	}
	if !foundMissingWarn {
		t.Fatalf("expected warning for missing path %q, got %+v", missing, res.Warnings)
	}

	body, err := LoadTemplateBody(byName["deploy"].Path)
	if err != nil {
		t.Fatalf("LoadTemplateBody: %v", err)
	}
	if body != "Deploy $1" {
		t.Fatalf("LoadTemplateBody = %q, want %q", body, "Deploy $1")
	}

	plainPath := filepath.Join(settingsDir, "plain.md")
	if err := os.WriteFile(plainPath, []byte("\nHello plain template\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	plainBody, err := LoadTemplateBody(plainPath)
	if err != nil || plainBody != "Hello plain template" {
		t.Fatalf("plain LoadTemplateBody = (%q, %v)", plainBody, err)
	}
}

func TestExpandTemplate(t *testing.T) {
	if got := ExpandTemplate("target=$1 all=$@", []string{"alpha", "beta"}); got != "target=alpha all=alpha beta" {
		t.Fatalf("got %q", got)
	}
	if got := ExpandTemplate("${1:-fallback}", nil); got != "fallback" {
		t.Fatalf("got %q", got)
	}
	if got := ExpandTemplate("${@:2:2}", []string{"a", "b", "c", "d"}); got != "b c" {
		t.Fatalf("got %q", got)
	}
	if got := ExpandTemplate("no placeholders", []string{"x", "y"}); !strings.Contains(got, "no placeholders") || !strings.Contains(got, "x y") {
		t.Fatalf("got %q", got)
	}
}
