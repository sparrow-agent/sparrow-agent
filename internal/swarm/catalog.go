package swarm

import (
	"fmt"
	"sort"
	"strings"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// ModelCatalog is a non-secret summary of models, aliases, connections and
// ready built-in providers available for worker routing.
type ModelCatalog struct {
	ParentModel   string
	ParentProv    string
	DefaultWorker string
	Aliases       []ModelCatalogEntry
	Connections   []ModelCatalogEntry
	Providers     []ModelCatalogEntry
}

// ModelCatalogEntry describes one model source without exposing credentials.
type ModelCatalogEntry struct {
	Name       string
	Kind       string
	Detail     string
	Configured bool
}

// Catalog builds a non-secret catalog from the current parent binding and
// config.toml ([swarm.models] and [connections]). Never prints API keys.
func (r *LLMResolver) Catalog(defaultWorkerModel string) ModelCatalog {
	parent := r.parent()
	cat := ModelCatalog{
		ParentModel:   parent.Model,
		ParentProv:    parent.ProviderName,
		DefaultWorker: defaultWorkerModel,
	}
	fileCfg := r.fileConfigSnapshot()

	if len(fileCfg.Swarm.Models) > 0 {
		names := make([]string, 0, len(fileCfg.Swarm.Models))
		for k := range fileCfg.Swarm.Models {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			cat.Aliases = append(cat.Aliases, ModelCatalogEntry{
				Name:       k,
				Kind:       "alias",
				Detail:     fileCfg.Swarm.Models[k],
				Configured: true,
			})
		}
	}

	if len(fileCfg.Connections) > 0 {
		names := make([]string, 0, len(fileCfg.Connections))
		for k := range fileCfg.Connections {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			conn := fileCfg.Connections[name]
			detail := firstNonEmptyTrimmed(conn.Model, conn.Provider, name)
			cat.Connections = append(cat.Connections, ModelCatalogEntry{
				Name:       name,
				Kind:       "connection",
				Detail:     detail,
				Configured: r.connectionHasKey(conn),
			})
		}
	}

	for _, name := range provider.ProviderNames() {
		spec, ok := provider.LookupProviderSpec(name)
		if !ok {
			continue
		}
		hasKey := !requiresAPIKey(name) || r.envAPIKey(name) != ""
		if !hasKey {
			continue
		}
		envHint := "local"
		if len(spec.EnvVars) > 0 && requiresAPIKey(name) {
			envHint = "$" + spec.EnvVars[0]
		}
		defaultID := ""
		if presets := provider.PresetsByProvider(name); len(presets) > 0 {
			defaultID = presets[0].ID
		}
		detail := envHint
		if defaultID != "" {
			detail = defaultID + " (" + envHint + ")"
		}
		cat.Providers = append(cat.Providers, ModelCatalogEntry{
			Name:       name,
			Kind:       "provider",
			Detail:     detail,
			Configured: true,
		})
	}
	return cat
}

// FormatCatalog renders a concise human-readable overview of available LLMs.
func (r *LLMResolver) FormatCatalog(defaultWorkerModel string) string {
	cat := r.Catalog(defaultWorkerModel)
	var b strings.Builder
	fmt.Fprintf(&b, "main model: %s", firstNonEmptyTrimmed(cat.ParentModel, "(unset)"))
	if cat.ParentProv != "" {
		fmt.Fprintf(&b, " (provider: %s)", cat.ParentProv)
	}
	def := firstNonEmptyTrimmed(cat.DefaultWorker, "inherit")
	fmt.Fprintf(&b, "\nswarm default worker model: %s", def)

	if len(cat.Aliases) > 0 {
		b.WriteString("\n\naliases ([swarm.models]):")
		for _, e := range cat.Aliases {
			fmt.Fprintf(&b, "\n  %-16s -> %s", e.Name, e.Detail)
		}
	}
	if len(cat.Connections) > 0 {
		b.WriteString("\n\nconnections (config.toml):")
		for _, e := range cat.Connections {
			state := "missing credential"
			if e.Configured {
				state = "configured"
			}
			fmt.Fprintf(&b, "\n  %-16s %s (%s)", e.Name, e.Detail, state)
		}
	}
	if len(cat.Providers) > 0 {
		b.WriteString("\n\nready providers:")
		for _, e := range cat.Providers {
			fmt.Fprintf(&b, "\n  %-16s %s", e.Name, e.Detail)
		}
	}
	b.WriteString("\n\noverride with: model=\"<id|alias|connection|connection:model> [@effort]\" on swarm calls")
	return b.String()
}

func (r *LLMResolver) connectionHasKey(conn pubconfig.Connection) bool {
	if strings.EqualFold(strings.TrimSpace(conn.Provider), "ollama") {
		return true
	}
	if ref := strings.TrimSpace(conn.Credential); ref != "" {
		key, err := provider.ResolveCredentialReference(provider.CredentialFilePath(), ref)
		return err == nil && strings.TrimSpace(key) != ""
	}
	if strings.TrimSpace(conn.BaseURL) != "" {
		// Custom gateway without a named credential reference: report missing
		// rather than borrowing unrelated ambient provider keys.
		return false
	}
	provName := strings.TrimSpace(conn.Provider)
	if provName == "" {
		if inferred, ok := provider.InferProviderFromModel(conn.Model); ok {
			provName = inferred
		}
	}
	if provName == "" {
		return false
	}
	if !requiresAPIKey(provName) {
		return true
	}
	return r.envAPIKey(provName) != ""
}
