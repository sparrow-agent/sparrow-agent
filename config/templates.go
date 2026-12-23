package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// TemplateSummary describes a discovered prompt template without its full body.
type TemplateSummary struct {
	Name         string        `json:"name"`
	Description  string        `json:"description,omitempty"`
	ArgumentHint string        `json:"argumentHint,omitempty"`
	Scope        ResourceScope `json:"scope"`
	Tier         string        `json:"tier"` // "project" | "global" | "package" | "settings"
	Path         string        `json:"path"`
}

// TemplateListResult bundles discovered templates, shadowed lower-tier entries,
// and non-fatal diagnostics.
type TemplateListResult struct {
	Templates []TemplateSummary  `json:"templates"`
	Shadowed  []ShadowedResource `json:"shadowed,omitempty"`
	Warnings  []ResourceWarning  `json:"warnings,omitempty"`
}

// ListTemplatesOptions configures prompt-template discovery.
type ListTemplatesOptions struct {
	// WorkingDir enables read-only scanning of <WorkingDir>/.sparrow/prompts.
	// Callers enforcing project trust policies should check trust before passing
	// WorkingDir.
	WorkingDir    string
	PackageDirs   []string // package-tier template files or directories
	SettingsPaths []string // settings-tier paths from config.toml `prompts`
}

type templateCandidate struct {
	summary TemplateSummary
	rank    int
}

const (
	templateRankSettings = 1
	templateRankPackage  = 2
	templateRankGlobal   = 3
	templateRankProject  = 4
)

// ListTemplates discovers prompt templates across project, global, package, and
// settings tiers following standard precedence:
// project > global > package > settings. Within the global tier, prompts/
// overrides legacy commands/ silently (last-write-wins).
func ListTemplates(opts ListTemplatesOptions) TemplateListResult {
	var res TemplateListResult
	winners := make(map[string]templateCandidate)

	register := func(c templateCandidate) {
		existing, ok := winners[c.summary.Name]
		if !ok {
			winners[c.summary.Name] = c
			return
		}
		switch {
		case existing.rank > c.rank:
			res.Shadowed = append(res.Shadowed, ShadowedResource{
				Name:  c.summary.Name,
				Scope: c.summary.Scope,
				Tier:  c.summary.Tier,
				Path:  c.summary.Path,
			})
		case existing.rank < c.rank:
			res.Shadowed = append(res.Shadowed, ShadowedResource{
				Name:  existing.summary.Name,
				Scope: existing.summary.Scope,
				Tier:  existing.summary.Tier,
				Path:  existing.summary.Path,
			})
			winners[c.summary.Name] = c
		default:
			// Same tier: last-write-wins without recording a shadow entry.
			winners[c.summary.Name] = c
		}
	}

	loadDir := func(dir string, scope ResourceScope, tier string, rank int, warnMissing bool) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				if warnMissing {
					res.Warnings = append(res.Warnings, ResourceWarning{Path: dir, Reason: fmt.Sprintf("prompts path not found: %v", err)})
				}
				return
			}
			res.Warnings = append(res.Warnings, ResourceWarning{Path: dir, Reason: fmt.Sprintf("read prompts dir: %v", err)})
			return
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".md") {
				continue
			}
			fullPath := filepath.Join(dir, e.Name())
			sum, err := parseTemplateSummary(fullPath, scope, tier)
			if err != nil {
				res.Warnings = append(res.Warnings, ResourceWarning{Path: fullPath, Reason: err.Error()})
				continue
			}
			register(templateCandidate{summary: sum, rank: rank})
		}
	}

	loadPath := func(p string, scope ResourceScope, tier string, rank int) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		info, err := os.Stat(p)
		if err != nil {
			res.Warnings = append(res.Warnings, ResourceWarning{Path: p, Reason: fmt.Sprintf("prompts path not found: %v", err)})
			return
		}
		if info.IsDir() {
			loadDir(p, scope, tier, rank, true)
			return
		}
		sum, err := parseTemplateSummary(p, scope, tier)
		if err != nil {
			res.Warnings = append(res.Warnings, ResourceWarning{Path: p, Reason: err.Error()})
			return
		}
		register(templateCandidate{summary: sum, rank: rank})
	}

	// Global tier: legacy commands/ first so prompts/ wins same-tier conflicts.
	if home := sparrowHomeDir(); home != "" {
		loadDir(filepath.Join(home, "commands"), ScopeUser, "global", templateRankGlobal, false)
		loadDir(filepath.Join(home, "prompts"), ScopeUser, "global", templateRankGlobal, false)
	}
	for _, p := range opts.SettingsPaths {
		loadPath(p, ScopeUser, "settings", templateRankSettings)
	}
	for _, p := range opts.PackageDirs {
		loadPath(p, ScopeUser, "package", templateRankPackage)
	}
	if wd := strings.TrimSpace(opts.WorkingDir); wd != "" {
		loadDir(filepath.Join(wd, ".sparrow", "prompts"), ScopeProject, "project", templateRankProject, false)
	}

	res.Templates = make([]TemplateSummary, 0, len(winners))
	for _, c := range winners {
		res.Templates = append(res.Templates, c.summary)
	}
	sort.Slice(res.Templates, func(i, j int) bool {
		return res.Templates[i].Name < res.Templates[j].Name
	})
	return res
}

func parseTemplateSummary(path string, scope ResourceScope, tier string) (TemplateSummary, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return TemplateSummary{}, fmt.Errorf("read prompt template: %w", err)
	}
	base := filepath.Base(path)
	name := strings.TrimSuffix(base, filepath.Ext(base))
	cmd, err := runtime.ParseUserCommand(name, data)
	if err != nil {
		return TemplateSummary{}, err
	}
	return TemplateSummary{
		Name:         cmd.Name,
		Description:  cmd.Description,
		ArgumentHint: cmd.ArgumentHint,
		Scope:        scope,
		Tier:         tier,
		Path:         path,
	}, nil
}

// LoadTemplateBody reads a prompt template file and returns its trimmed body
// with any leading YAML frontmatter stripped.
func LoadTemplateBody(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read prompt template %s: %w", path, err)
	}
	text := strings.TrimPrefix(string(data), "\ufeff")
	trimmed := strings.TrimLeft(text, "\r\n")
	if strings.HasPrefix(trimmed, "---") {
		body, err := runtime.ReadSkillBody(strings.NewReader(text))
		if err != nil {
			return "", fmt.Errorf("prompt template %s: %w", path, err)
		}
		return body, nil
	}
	return strings.TrimSpace(text), nil
}

// ExpandTemplate expands template against tokenized args, supporting
// positional ($1, $2), all-args ($@, $ARGUMENTS), defaults (${1:-default}),
// and slices (${@:N}, ${@:N:L}).
func ExpandTemplate(template string, args []string) string {
	return runtime.ExpandTemplate(template, args)
}
