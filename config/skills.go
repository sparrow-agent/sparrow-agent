package config

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/builtinskills"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// ResourceScope distinguishes builtin, user-global, and project-local resources.
type ResourceScope string

const (
	ScopeBuiltin ResourceScope = "builtin"
	ScopeUser    ResourceScope = "user"
	ScopeProject ResourceScope = "project"
)

// ResourceWarning reports a non-fatal parse, load, or conflict issue.
type ResourceWarning struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ShadowedResource records a lower-priority resource shadowed by a
// higher-priority one.
type ShadowedResource struct {
	Name  string        `json:"name"`
	Scope ResourceScope `json:"scope"`
	Tier  string        `json:"tier,omitempty"`
	Path  string        `json:"path,omitempty"`
}

// SkillSummary holds lightweight metadata loaded at discovery time.
// The full SKILL.md markdown body is NOT loaded into memory here (pi v1.8 style).
type SkillSummary struct {
	Name                   string        `json:"name"`
	Description            string        `json:"description"`
	Scope                  ResourceScope `json:"scope"`
	Path                   string        `json:"path"`
	AllowedTools           []string      `json:"allowedTools,omitempty"`
	Model                  string        `json:"model,omitempty"`
	DisableModelInvocation bool          `json:"disableModelInvocation,omitempty"`
}

// SkillDetail includes the lazily loaded markdown body on demand.
type SkillDetail struct {
	SkillSummary
	Body string `json:"body"`
}

// ListSkillsOptions configures skill discovery.
type ListSkillsOptions struct {
	// WorkingDir enables read-only scanning of project .sparrow/skills and
	// .agents/skills. Callers enforcing project trust policies should check
	// trust before passing WorkingDir.
	WorkingDir string
	ExtraDirs  []string // additional user-scoped directories to scan
	// IncludeDisabled controls whether skills with disable-model-invocation=true
	// are returned. Because Go's zero value is false, UI listings should pass
	// IncludeDisabled: true explicitly.
	IncludeDisabled bool
	// BootstrapBuiltins writes embedded built-in skills into the user skills
	// directory before scanning. Defaults to false for read-only discovery.
	BootstrapBuiltins bool
}

const builtinSkillPathPrefix = "builtin://"

// ListSkills discovers skills in priority order (project > user > builtin)
// using streaming frontmatter parsing so markdown bodies are never loaded into
// memory. When BootstrapBuiltins is false (the default), embedded built-in
// skills are read directly from the binary without touching disk.
//
// Higher-priority skills shadowing built-in skills succeed silently without
// emitting warnings (CLI first-run bootstrap copies built-ins into the user
// skills directory). Conflicts between non-builtin sources emit warnings.
func ListSkills(opts ListSkillsOptions) ([]SkillSummary, []ResourceWarning) {
	homeDir := sparrowHomeDir()
	primarySkillsDir := userSkillsDir()
	if opts.BootstrapBuiltins {
		builtinskills.Bootstrap(homeDir, primarySkillsDir, nil)
	}

	type scanDir struct {
		dir   string
		scope ResourceScope
	}
	var dirs []scanDir
	if wd := strings.TrimSpace(opts.WorkingDir); wd != "" {
		dirs = append(dirs,
			scanDir{dir: filepath.Join(wd, ".sparrow", "skills"), scope: ScopeProject},
			scanDir{dir: filepath.Join(wd, ".agents", "skills"), scope: ScopeProject},
		)
	}
	if primarySkillsDir != "" {
		dirs = append(dirs, scanDir{dir: primarySkillsDir, scope: ScopeUser})
	}
	if homeDir != "" {
		dirs = append(dirs, scanDir{dir: filepath.Join(homeDir, "skills"), scope: ScopeUser})
	}
	for _, extra := range opts.ExtraDirs {
		if trimmed := strings.TrimSpace(extra); trimmed != "" {
			dirs = append(dirs, scanDir{dir: trimmed, scope: ScopeUser})
		}
	}

	seenDirs := make(map[string]bool, len(dirs))
	seenNames := make(map[string]SkillSummary)
	var warnings []ResourceWarning

	addSkill := func(sum SkillSummary) {
		if winner, exists := seenNames[sum.Name]; exists {
			if sum.Scope != ScopeBuiltin {
				warnings = append(warnings, ResourceWarning{
					Path:   sum.Path,
					Reason: fmt.Sprintf("skill %q shadowed by %s (%s)", sum.Name, winner.Scope, winner.Path),
				})
			}
			return
		}
		seenNames[sum.Name] = sum
	}

	for _, sd := range dirs {
		cleanDir := filepath.Clean(sd.dir)
		if abs, err := filepath.Abs(cleanDir); err == nil {
			cleanDir = abs
		}
		if seenDirs[cleanDir] {
			continue
		}
		seenDirs[cleanDir] = true

		skills, warns := runtime.LoadSkillsDirWithWarnings(sd.dir)
		for _, w := range warns {
			warnings = append(warnings, ResourceWarning{Path: w.Path, Reason: w.Reason})
		}
		for _, sk := range skills {
			addSkill(skillSummaryFromRuntime(sk, sd.scope))
		}
	}

	// Read embedded built-in skills directly without writing to disk.
	for _, set := range builtinskills.Manifest() {
		for _, name := range set.Skills {
			fsPath := path.Join(set.Root, name, "SKILL.md")
			virtPath := fmt.Sprintf("%s%s/%s/SKILL.md", builtinSkillPathPrefix, set.Name, name)
			f, err := set.FS.Open(fsPath)
			if err != nil {
				warnings = append(warnings, ResourceWarning{Path: virtPath, Reason: fmt.Sprintf("open builtin skill: %v", err)})
				continue
			}
			sk, warns, parseErr := runtime.ParseSkillFrontmatter(virtPath, f)
			_ = f.Close()
			if parseErr != nil {
				warnings = append(warnings, ResourceWarning{Path: virtPath, Reason: parseErr.Error()})
				continue
			}
			for _, w := range warns {
				warnings = append(warnings, ResourceWarning{Path: w.Path, Reason: w.Reason})
			}
			addSkill(skillSummaryFromRuntime(sk, ScopeBuiltin))
		}
	}

	out := make([]SkillSummary, 0, len(seenNames))
	for _, sum := range seenNames {
		if !opts.IncludeDisabled && sum.DisableModelInvocation {
			continue
		}
		out = append(out, sum)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out, warnings
}

// LoadSkillBody loads a skill's metadata and full markdown body on demand.
// Synthetic "builtin://<set>/<name>/SKILL.md" paths returned by ListSkills are
// read directly from the embedded built-in skill manifest.
func LoadSkillBody(skillPath string) (SkillDetail, error) {
	if strings.HasPrefix(skillPath, builtinSkillPathPrefix) {
		return loadBuiltinSkillBody(skillPath)
	}
	f, err := os.Open(skillPath)
	if err != nil {
		return SkillDetail{}, fmt.Errorf("open skill %s: %w", skillPath, err)
	}
	defer f.Close()
	sk, _, err := runtime.ParseSkillFrontmatter(skillPath, f)
	if err != nil {
		return SkillDetail{}, fmt.Errorf("skill %s: %w", skillPath, err)
	}
	body, err := sk.LoadBody()
	if err != nil {
		return SkillDetail{}, err
	}
	return SkillDetail{
		SkillSummary: skillSummaryFromRuntime(sk, inferSkillScope(skillPath)),
		Body:         body,
	}, nil
}

func loadBuiltinSkillBody(virtPath string) (SkillDetail, error) {
	rel := strings.TrimPrefix(virtPath, builtinSkillPathPrefix)
	parts := strings.Split(rel, "/")
	if len(parts) < 3 || parts[len(parts)-1] != "SKILL.md" {
		return SkillDetail{}, fmt.Errorf("invalid builtin skill path %q", virtPath)
	}
	setName := parts[0]
	skillName := strings.Join(parts[1:len(parts)-1], "/")
	for _, set := range builtinskills.Manifest() {
		if set.Name != setName {
			continue
		}
		fsPath := path.Join(set.Root, skillName, "SKILL.md")
		f1, err := set.FS.Open(fsPath)
		if err != nil {
			return SkillDetail{}, fmt.Errorf("open builtin skill %q: %w", virtPath, err)
		}
		sk, _, parseErr := runtime.ParseSkillFrontmatter(virtPath, f1)
		_ = f1.Close()
		if parseErr != nil {
			return SkillDetail{}, fmt.Errorf("builtin skill %q: %w", virtPath, parseErr)
		}
		f2, err := set.FS.Open(fsPath)
		if err != nil {
			return SkillDetail{}, fmt.Errorf("open builtin skill %q: %w", virtPath, err)
		}
		body, bodyErr := runtime.ReadSkillBody(f2)
		_ = f2.Close()
		if bodyErr != nil {
			return SkillDetail{}, fmt.Errorf("builtin skill %q: %w", virtPath, bodyErr)
		}
		return SkillDetail{
			SkillSummary: skillSummaryFromRuntime(sk, ScopeBuiltin),
			Body:         body,
		}, nil
	}
	return SkillDetail{}, fmt.Errorf("builtin skill %q not found", virtPath)
}

func skillSummaryFromRuntime(sk *runtime.Skill, scope ResourceScope) SkillSummary {
	var allowed []string
	if len(sk.Frontmatter.AllowedTools) > 0 {
		allowed = append([]string(nil), sk.Frontmatter.AllowedTools...)
	}
	return SkillSummary{
		Name:                   sk.Frontmatter.Name,
		Description:            sk.Frontmatter.Description,
		Scope:                  scope,
		Path:                   sk.Path,
		AllowedTools:           allowed,
		Model:                  sk.Frontmatter.Model,
		DisableModelInvocation: sk.Frontmatter.DisableModelInvocation,
	}
}

func inferSkillScope(skillPath string) ResourceScope {
	clean := filepath.Clean(skillPath)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	for _, root := range []string{userSkillsDir(), filepath.Join(sparrowHomeDir(), "skills")} {
		if root == "" {
			continue
		}
		cleanRoot := filepath.Clean(root)
		if abs, err := filepath.Abs(cleanRoot); err == nil {
			cleanRoot = abs
		}
		if isPathWithin(clean, cleanRoot) {
			return ScopeUser
		}
	}
	slash := filepath.ToSlash(clean)
	if strings.Contains(slash, "/.sparrow/skills/") || strings.Contains(slash, "/.agents/skills/") {
		return ScopeProject
	}
	return ScopeUser
}

func isPathWithin(target, root string) bool {
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func sparrowHomeDir() string {
	if dir := strings.TrimSpace(os.Getenv("SPARROW_HOME")); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".sparrow")
}

func userSkillsDir() string {
	if dir := strings.TrimSpace(os.Getenv("SPARROW_SKILLS_DIR")); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".agents", "skills")
}
