// Package prompts holds the slash-command registry assembly shared by the REPL
// (internal/cli/repl) and the forthcoming TUI (internal/cli/tui). It was sunk
// out of the repl package (#383) so both front-ends wire the same built-in,
// live-state, plugin-declared, prompt-template and skill commands from one
// owner, avoiding drift between the two command surfaces.
//
// The logic here is a verbatim move of repl's former private
// buildSlashRegistry/loadPromptPaths/promptTemplateSources (plus their
// register helpers), exported unchanged so REPL behavior is identical.
package prompts

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// PromptTemplateSources carries the prompt-template discovery sources that
// BuildSlashRegistry loads beyond the global ~/.sparrow/{commands,prompts} dirs.
// Settings is the config.toml `prompts` array (TierSettings); CLI is the
// --prompt-template flag list (TierCLI, wired in #339). Each entry is a file or
// directory (loaded non-recursively). Missing paths are warned and skipped.
type PromptTemplateSources struct {
	Settings []string
	CLI      []string
	// Disable (--no-prompt-templates) turns off all prompt-template discovery
	// (global, project, settings, CLI); built-ins and skills are unaffected.
	Disable bool
	// ProjectDir is the project-local prompts dir (.sparrow/prompts in the working
	// dir), loaded at the project tier only when ProjectTrusted is true.
	ProjectDir string
	// ProjectTrusted reports whether the working directory is trusted; project
	// templates load only then (mirrors pi: project prompts after the project is
	// trusted).
	ProjectTrusted bool
}

// LoadPromptPaths loads prompt templates from each path (file or dir), skipping
// and warning on stderr for paths that don't exist or fail to read. It is
// tier-agnostic; the caller registers each result at the desired tier.
func LoadPromptPaths(paths []string) []runtime.SlashCommand {
	cmds, warns := loadPromptPathsWithWarnings(paths)
	for _, w := range warns {
		fmt.Fprintf(os.Stderr, "sparrow: %s\n", w)
	}
	return cmds
}

func loadPromptPathsWithWarnings(paths []string) ([]runtime.SlashCommand, []string) {
	var out []runtime.SlashCommand
	var warnings []string
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("prompts path %q not found, skipping", p))
			continue
		}
		var cmds []runtime.SlashCommand
		if info.IsDir() {
			cmds, err = runtime.LoadUserCommandsDir(p)
		} else {
			c, e := runtime.LoadPromptFile(p)
			if e != nil {
				err = e
			} else {
				cmds = []runtime.SlashCommand{c}
			}
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("prompts path %q: %v", p, err))
			continue
		}
		out = append(out, cmds...)
	}
	return out, warnings
}

// BuildSlashRegistry assembles the slash-command registry and prints any
// non-fatal diagnostics (missing prompt paths, shadowed commands) to stderr.
func BuildSlashRegistry(live *cli.LiveConfig, creds *provider.CredentialStore, skills []*runtime.Skill, mgr *plugin.Manager, srcs PromptTemplateSources) (*runtime.SlashRegistry, error) {
	reg, warns, err := BuildSlashRegistryWithWarnings(live, creds, skills, mgr, srcs)
	for _, w := range warns {
		fmt.Fprintf(os.Stderr, "sparrow: %s\n", w)
	}
	return reg, err
}

// BuildSlashRegistryWithWarnings assembles the slash-command registry and
// returns non-fatal diagnostics (missing prompt paths, shadowed commands) instead
// of writing them to stderr, so TUI callers can render them inside the session.
func BuildSlashRegistryWithWarnings(live *cli.LiveConfig, creds *provider.CredentialStore, skills []*runtime.Skill, mgr *plugin.Manager, srcs PromptTemplateSources) (*runtime.SlashRegistry, []string, error) {
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, creds)
	RegisterPluginCommands(reg, mgr)
	var warnings []string
	// --no-prompt-templates disables all prompt-template discovery (global,
	// settings, CLI); built-in slash commands and skills are unaffected.
	if !srcs.Disable {
		dir := os.Getenv("SPARROW_HOME")
		if dir == "" {
			if home, err := os.UserHomeDir(); err == nil {
				dir = filepath.Join(home, ".sparrow")
			}
		}
		if dir != "" {
			// Load user prompt templates from both the legacy ~/.sparrow/commands and
			// the pi-aligned ~/.sparrow/prompts (both non-recursive, global tier).
			// Loading commands first means a same-named template in prompts/
			// overrides the legacy one (last-write-wins within the global tier). A
			// missing directory is not an error (LoadUserCommandsDir returns nil,
			// nil for IsNotExist).
			for _, sub := range []string{"commands", "prompts"} {
				cmds, err := runtime.LoadUserCommandsDir(filepath.Join(dir, sub))
				if err != nil {
					return reg, warnings, err
				}
				for _, c := range cmds {
					reg.AddUser(c)
				}
			}
		}
		// Settings-tier templates from the config.toml `prompts` array, then
		// CLI-tier templates from --prompt-template. Each entry is a file or
		// dir; missing paths are warned and skipped.
		settingsCmds, settingsWarns := loadPromptPathsWithWarnings(srcs.Settings)
		warnings = append(warnings, settingsWarns...)
		for _, c := range settingsCmds {
			reg.AddSettings(c)
		}
		cliCmds, cliWarns := loadPromptPathsWithWarnings(srcs.CLI)
		warnings = append(warnings, cliWarns...)
		for _, c := range cliCmds {
			reg.AddCLI(c)
		}
		// Project-tier templates from .sparrow/prompts in the working directory,
		// loaded only when the project is trusted (mirrors pi). A missing dir is
		// not an error. Overrides global/settings/CLI (project tier is higher).
		if srcs.ProjectTrusted && srcs.ProjectDir != "" {
			cmds, err := runtime.LoadUserCommandsDir(srcs.ProjectDir)
			if err != nil {
				return reg, warnings, err
			}
			for _, c := range cmds {
				reg.AddProject(c)
			}
		}
	}
	// Register skills as /skill-name commands from the pre-loaded set (shared with
	// prompt injection in setupAgentEnv, so the directory is read once). All
	// skills — including disable-model-invocation ones — get a slash command; the
	// prompt-injection side filters the disabled ones. Under --no-skills the set
	// is empty, so nothing is registered.
	for _, s := range skills {
		reg.AddSkill(s.SlashCommand())
	}
	if sh := reg.Shadowed(); len(sh) > 0 {
		parts := make([]string, len(sh))
		for i, e := range sh {
			parts[i] = e.String()
		}
		warnings = append(warnings, fmt.Sprintf("commands shadowed by higher-priority source (rename to use): %v", parts))
	}
	return reg, warnings, nil
}

// RegisterPluginCommands installs each plugin-declared slash command
// (Manager.Commands()) into the registry as a hybrid (Run) command. Invoking it
// RPCs the owning plugin (Plugin.CallCommand), returns the plugin's
// notifications as the outcome Message, and returns the plugin's Prompt to run
// as the next turn. Plugin commands are registered with AddPlugin so a same-named
// built-in still wins (existing precedence preserved) and a collision is
// reported as shadowed. mgr may be nil (no plugins), in which case this is a
// no-op.
//
// The args passed to CallCommand are the invocation's raw argument text encoded
// as a JSON string (json.RawMessage of a quoted string), never null: the host
// (node #263) expects a JSON string for a no-arg command, so a bare "/cmd"
// sends `""` rather than nil. Each command captures its own plugin and spec name
// (loop variables copied per-iteration).
func RegisterPluginCommands(reg *runtime.SlashRegistry, mgr *plugin.Manager) {
	if mgr == nil {
		return
	}
	for _, pc := range mgr.Commands() {
		pc := pc // capture per iteration
		reg.AddPlugin(runtime.SlashCommand{
			Name:        pc.Spec.Name,
			Description: pc.Spec.Description,
			Run: func(args string) (message, prompt string) {
				// Encode the raw arg text as a JSON string ("" for no args), matching
				// the host's CommandCallParams.Args contract (a JSON string, never
				// null). json.Marshal of a Go string always succeeds.
				raw, _ := json.Marshal(args)
				res, err := pc.Plugin.CallCommand(context.Background(), pc.Spec.Name, json.RawMessage(raw))
				if err != nil {
					return fmt.Sprintf("plugin command %q failed: %v", pc.Spec.Name, err), ""
				}
				return formatNotifications(res.Notifications), res.Prompt
			},
		})
	}
}

// formatNotifications renders a plugin command's notifications into a single
// block to surface to the user, one per line, prefixed by their type (when set)
// so severity is visible. Returns "" when there are none.
// fetchModelCatalog implements "/models fetch" (issue #566): query the live
// provider's endpoint for its real model catalog, cache the ids on live for
// /model switching, and summarize the result. Errors degrade gracefully — the
// static preset listing remains the source of truth for switching.
func fetchModelCatalog(live *cli.LiveConfig, creds *provider.CredentialStore) string {
	if creds == nil {
		return "models: fetch unavailable (no credential store); /models shows the static presets"
	}
	spec, ok := provider.LookupProviderSpec(live.ProviderName)
	if !ok {
		return fmt.Sprintf("models: fetch unavailable: unknown provider %q; /models shows the static presets", live.ProviderName)
	}
	baseURL := live.BaseURL
	if strings.TrimSpace(baseURL) == "" {
		baseURL = spec.DefaultBaseURL
	}
	protocol := live.Protocol
	if strings.TrimSpace(protocol) == "" {
		protocol = spec.Protocol
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ids, err := provider.FetchRemoteModels(ctx, baseURL, protocol, creds.GetAPIKey(ctx, live.ProviderName))
	if err != nil {
		return fmt.Sprintf("models: fetch failed: %v\nrun /models for the static presets", err)
	}
	live.FetchedModels = ids
	live.FetchedAt = time.Now()
	preview := ids
	if len(preview) > 8 {
		preview = ids[:8]
	}
	return fmt.Sprintf("models: fetched %d models from %s (%s):\n  %s\nswitch with /model <id>; run /models for the static presets",
		len(ids), strings.TrimRight(baseURL, "/"), live.ProviderName, strings.Join(preview, "\n  "))
}

func formatNotifications(notes []plugin.CommandNotification) string {
	if len(notes) == 0 {
		return ""
	}
	var b strings.Builder
	for i, n := range notes {
		if i > 0 {
			b.WriteString("\n")
		}
		if n.Type != "" {
			b.WriteString("[")
			b.WriteString(n.Type)
			b.WriteString("] ")
		}
		b.WriteString(n.Message)
	}
	return b.String()
}

// ModelChoice describes one configured `[[models]]` item for both the TUI
// model picker and the REPL `/model` listing.
type ModelChoice struct {
	ID            string
	Label         string
	Provider      string
	BaseURL       string
	Protocol      string
	Credential    string
	CredStatus    string // "set" | "not set" | "local"
	ThinkingLevel string
	ContextWindow int
	Active        bool
	Default       bool
}

// DisplayLabel returns the user-facing name for the choice, falling back to ID.
func (c ModelChoice) DisplayLabel() string {
	if c.Label != "" {
		return c.Label
	}
	return c.ID
}

// FormattedName returns "Label (ID)" when a distinct label is configured, else
// DisplayLabel().
func (c ModelChoice) FormattedName() string {
	if c.Label != "" && c.Label != c.ID {
		return fmt.Sprintf("%s (%s)", c.Label, c.ID)
	}
	return c.DisplayLabel()
}

// FormatMeta renders the bracketed metadata summary (provider, base URL, key
// status, context window) shared by the TUI picker and REPL `/model` listing.
func (c ModelChoice) FormatMeta() string {
	parts := make([]string, 0, 5)
	if c.Provider != "" {
		parts = append(parts, c.Provider)
	}
	if c.BaseURL != "" {
		parts = append(parts, c.BaseURL)
	}
	if c.CredStatus != "" {
		parts = append(parts, "key: "+c.CredStatus)
	}
	if c.ContextWindow > 0 {
		parts = append(parts, "ctx: "+cli.FormatTokenCount(c.ContextWindow))
	}
	if c.ThinkingLevel != "" {
		parts = append(parts, "think: "+c.ThinkingLevel)
	}
	return strings.Join(parts, ", ")
}

// BuildModelChoices converts live.ConfiguredModels into display-ready choices
// with resolved provider/endpoint metadata, credential readiness, and active-model status.
func BuildModelChoices(live *cli.LiveConfig, creds *provider.CredentialStore) []ModelChoice {
	if live == nil || len(live.ConfiguredModels) == 0 {
		return nil
	}
	choices := make([]ModelChoice, 0, len(live.ConfiguredModels))
	for _, entry := range live.ConfiguredModels {
		res, err := cli.ResolveConfiguredModel(entry, live.DefaultBaseURL, live.DefaultProtocol, os.Getenv)
		provName := entry.Provider
		baseURL := entry.BaseURL
		protocol := entry.Protocol
		if err == nil {
			provName = res.ProviderName
			if res.BaseURL != "" {
				baseURL = res.BaseURL
			}
			if res.Protocol != "" {
				protocol = res.Protocol
			}
		}
		effURL, effProto := provider.EffectiveEndpoint(provName, baseURL, protocol, os.Getenv)
		if baseURL == "" {
			baseURL = effURL
		}
		if protocol == "" {
			protocol = effProto
		}
		credInfo := inspectEntryCredential(entry, provName, creds, live, res)
		credStatus := "not set"
		if credInfo.NotNeeded {
			credStatus = "local"
		} else if credInfo.Set {
			credStatus = "set"
		}
		resolvedID := entry.ID
		if err == nil && res.ModelID != "" {
			resolvedID = res.ModelID
		}
		entryWindow, _ := entry.ContextWindow.ResolveContextWindow()
		ctxWindow := cli.ResolveContextWindow(live.ContextWindowOverride, entryWindow, provName, resolvedID, live.DefaultContextWindow)
		var entryThinking agentcore.ThinkingLevel
		if lvl, err := config.ParseThinkingLevel(entry.ThinkingLevel); err == nil {
			entryThinking = agentcore.ThinkingLevel(lvl)
		}
		choices = append(choices, ModelChoice{
			ID:            entry.ID,
			Label:         entry.Label,
			Provider:      provName,
			BaseURL:       baseURL,
			Protocol:      protocol,
			Credential:    entry.Credential,
			CredStatus:    credStatus,
			ThinkingLevel: string(cli.ResolveModelThinkingLevel(live.ThinkingLevelOverride, entryThinking, "")),
			ContextWindow: ctxWindow,
			Active:        isActiveModelChoice(entry, res, err, live),
			Default:       live.DefaultModel != "" && entry.ID == live.DefaultModel,
		})
	}
	return choices
}

// A CLI key bound to a named connection follows models on that route only.
// The picker and actual switch must agree on which credential can be used.
func hasScopedCLIKey(live *cli.LiveConfig, entry config.ModelConfig, res cli.ConfiguredModelResolution, creds *provider.CredentialStore) bool {
	return entry.Connection != "" && live.ActiveModelEntry != nil && live.ActiveModelEntry.Connection == entry.Connection &&
		live.ProviderName == res.ProviderName && live.BaseURL == res.BaseURL && live.Protocol == res.Protocol &&
		creds != nil && creds.HasActiveOverrideSource(res.ProviderName, "cli --api-key")
}

func inspectEntryCredential(entry config.ModelConfig, provName string, creds *provider.CredentialStore, live *cli.LiveConfig, res cli.ConfiguredModelResolution) provider.CredentialInfo {
	if hasScopedCLIKey(live, entry, res, creds) {
		return creds.InspectCredential(context.Background(), provName, os.Getenv)
	}
	if creds != nil && creds.HasOverrideSource(provName, "cli --api-key") {
		if entry.Connection != "" && live.BaseURL != res.BaseURL {
			return provider.CredentialInfo{}
		}
		return creds.InspectBaseCredential(context.Background(), provName, os.Getenv)
	}
	if entry.Credential != "" {
		return provider.InspectNamedCredential(provider.CredentialFilePath(), entry.Credential)
	}
	base := creds.InspectBaseCredential(context.Background(), provName, os.Getenv)
	if entry.Connection != "" && base.Set {
		return provider.CredentialInfo{}
	}
	return base
}

func isActiveModelChoice(entry config.ModelConfig, res cli.ConfiguredModelResolution, resolveErr error, live *cli.LiveConfig) bool {
	if live == nil {
		return false
	}
	if live.ActiveModelEntry != nil && (entry.Connection != "" || live.ActiveModelEntry.Connection != "") {
		return live.ActiveModelEntry.ID == entry.ID
	}
	matchID := live.Model == entry.ID || (resolveErr == nil && res.ModelID != "" && live.Model == res.ModelID)
	if !matchID {
		return false
	}
	if resolveErr == nil && res.ProviderName != "" && live.ProviderName != "" && res.ProviderName != live.ProviderName {
		return false
	}
	if live.EntryScoped && resolveErr == nil && res.BaseURL != live.BaseURL {
		return false
	}
	if entry.BaseURL != "" && live.BaseURL != "" && entry.BaseURL != live.BaseURL {
		return false
	}
	if live.ActiveCredential != "" && entry.Credential != live.ActiveCredential {
		return false
	}
	if entry.Credential != "" && live.ActiveCredential != "" && entry.Credential != live.ActiveCredential {
		return false
	}
	return true
}

// FormatModelList renders the configured `[[models]]` catalog as plain text for
// REPL (`--no-tui`) and fallback `/model` invocations.
func FormatModelList(live *cli.LiveConfig, creds *provider.CredentialStore) string {
	choices := BuildModelChoices(live, creds)
	if len(choices) == 0 {
		if live == nil {
			return "no models configured"
		}
		return fmt.Sprintf("model: %s (provider: %s)\nrun /models to see presets, or /model <id> to switch", live.Model, live.ProviderName)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "configured models (active: %s, switch with /model <id>):", live.Model)
	for _, c := range choices {
		marker := " "
		if c.Active {
			marker = "*"
		}
		name := c.FormattedName()
		if c.Default {
			name += " · default"
		}
		meta := c.FormatMeta()
		if meta != "" {
			fmt.Fprintf(&b, "\n  %s %s  [%s]", marker, name, meta)
		} else {
			fmt.Fprintf(&b, "\n  %s %s", marker, name)
		}
	}
	return b.String()
}

// SwitchModel switches live to the requested model id using the same
// configured-entry / fetched-catalog / heuristic precedence as the /model
// command. It returns the user-facing status message and whether the switch
// succeeded (failed switches leave live untouched).
func SwitchModel(live *cli.LiveConfig, creds *provider.CredentialStore, id string) (string, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "model: missing model id", false
	}
	if live == nil {
		return "model: unavailable", false
	}
	// 1. Configured [[models]] entries take priority over heuristics so
	// custom gateway ids are never hijacked to OpenRouter.
	if entry, ok := config.LookupModel(live.ConfiguredModels, id); ok {
		res, err := cli.ResolveConfiguredModel(entry, live.DefaultBaseURL, live.DefaultProtocol, os.Getenv)
		if err != nil {
			return fmt.Sprintf("model: cannot switch to %q: %v", id, err), false
		}
		scopedKey := hasScopedCLIKey(live, entry, res, creds)
		cliKeyWins := scopedKey || creds != nil && creds.HasOverrideSource(res.ProviderName, "cli --api-key")
		if entry.Connection != "" {
			if err := entry.ValidateOutput(); err != nil {
				return "model: " + err.Error(), false
			}
			if cliKeyWins && live.BaseURL != res.BaseURL {
				return "model: cannot reuse --api-key on another connection", false
			}
			if !cliKeyWins && entry.Credential == "" && creds != nil && creds.InspectBaseCredential(nil, res.ProviderName, os.Getenv).Set {
				return "model: connection needs its own credential", false
			}
		}
		if entry.Credential != "" && !cliKeyWins {
			key, err := provider.ResolveCredentialReference(provider.CredentialFilePath(), entry.Credential)
			if err != nil {
				return fmt.Sprintf("model: cannot switch to %q: credential %q: %v", id, entry.Credential, err), false
			}
			if strings.TrimSpace(key) == "" {
				return "model: empty credential", false
			}
			if creds != nil {
				creds.SetActiveOverride(res.ProviderName, key, fmt.Sprintf("config credential %q", entry.Credential))
			}
		} else if creds != nil && !scopedKey {
			creds.ClearActiveOverride()
		}
		live.Model = res.ModelID
		if live.ProviderName != res.ProviderName || live.BaseURL != res.BaseURL || live.Protocol != res.Protocol {
			live.FetchedModels = nil
			live.FetchedAt = time.Time{}
		}
		live.ProviderName = res.ProviderName
		live.ProviderExplicit = strings.TrimSpace(entry.Provider) != ""
		live.Provider = res.Provider
		live.BaseURL = res.BaseURL
		live.Protocol = res.Protocol
		entryWindow, _ := entry.ContextWindow.ResolveContextWindow()
		live.ContextWindow = cli.ResolveContextWindow(live.ContextWindowOverride, entryWindow, res.ProviderName, res.ModelID, live.DefaultContextWindow)
		prevThinking := live.ThinkingLevel
		live.ThinkingLevel = resolveSwitchThinkingLevel(live, entry.ThinkingLevel)
		if scopedKey {
			live.ActiveCredential = entry.ID
		} else if cliKeyWins {
			live.ActiveCredential = ""
		} else {
			live.ActiveCredential = entry.Credential
		}
		live.ActiveModelEntry = cli.CloneModelEntry(&entry)
		live.EntryScoped = true
		if live.OnModelSwitch != nil {
			live.OnModelSwitch(live, creds)
		}
		extra := ""
		if res.BaseURL != "" {
			extra = "base URL: " + res.BaseURL
		}
		return formatSwitchMessage(res.ModelID, res.ProviderName, extra, prevThinking, live.ThinkingLevel), true
	}
	// 2. An id from the fetched online catalog (issue #566) stays on the
	// gateway that served it: resolve with the live provider name
	// explicit instead of the heuristic chain, which could route a
	// gateway-specific id to OpenRouter.
	if providerName := live.ProviderName; len(live.FetchedModels) > 0 && slices.Contains(live.FetchedModels, id) {
		prov, name, err := provider.ResolveProvider(id, live.BaseURL, live.Protocol, providerName, os.Getenv)
		if err != nil {
			return fmt.Sprintf("model: cannot switch to %q: %v", id, err), false
		}
		live.Model = id
		if live.ProviderName != name {
			live.FetchedModels = nil
			live.FetchedAt = time.Time{}
		}
		// Pin this fetched ID to its serving provider while preserving the
		// original ProviderExplicit setting for unrelated child models.
		live.ProviderName = name
		live.Provider = prov
		live.ActiveModelEntry = nil
		live.ContextWindow = cli.ResolveContextWindow(live.ContextWindowOverride, 0, name, id, live.DefaultContextWindow)
		prevThinking := live.ThinkingLevel
		live.ThinkingLevel = resolveSwitchThinkingLevel(live, "")
		if live.OnModelSwitch != nil {
			live.OnModelSwitch(live, creds)
		}
		return formatSwitchMessage(id, name, "from fetched catalog", prevThinking, live.ThinkingLevel), true
	}
	// 3. Heuristic resolution: if leaving an entry-scoped [[models]]
	// selection, restore the startup default base URL / protocol so an
	// earlier custom gateway URL does not bleed into built-in presets.
	baseURL, protocol := live.BaseURL, live.Protocol
	if live.EntryScoped {
		baseURL, protocol = live.DefaultBaseURL, live.DefaultProtocol
	}
	prov, providerName, err := provider.ResolveProvider(id, baseURL, protocol, "", os.Getenv)
	if err != nil {
		return fmt.Sprintf("model: cannot switch to %q: %v", id, err), false
	}
	if creds != nil {
		creds.ClearActiveOverride()
	}
	model := provider.ResolvedModelID(prov, providerName, provider.CanonicalizeModel(id))
	live.Model = model
	if live.ProviderName != providerName || live.BaseURL != baseURL || live.Protocol != protocol {
		live.FetchedModels = nil
		live.FetchedAt = time.Time{}
	}
	live.ProviderName = providerName
	live.ProviderExplicit = false
	live.Provider = prov
	live.BaseURL = baseURL
	live.Protocol = protocol
	live.ActiveModelEntry = nil
	live.ContextWindow = cli.ResolveContextWindow(live.ContextWindowOverride, 0, providerName, model, live.DefaultContextWindow)
	prevThinking := live.ThinkingLevel
	live.ThinkingLevel = resolveSwitchThinkingLevel(live, "")
	live.ActiveCredential = ""
	live.EntryScoped = false
	if live.OnModelSwitch != nil {
		live.OnModelSwitch(live, creds)
	}
	return formatSwitchMessage(model, providerName, "", prevThinking, live.ThinkingLevel), true
}

func formatSwitchMessage(model, providerName, extra string, prevThinking, newThinking agentcore.ThinkingLevel) string {
	parts := make([]string, 0, 3)
	parts = append(parts, "provider: "+providerName)
	if extra != "" {
		parts = append(parts, extra)
	}
	if newThinking != "" && newThinking != prevThinking {
		parts = append(parts, "thinking: "+string(newThinking))
	}
	return fmt.Sprintf("model switched to %s (%s)", model, strings.Join(parts, ", "))
}

// resolveSwitchThinkingLevel computes the thinking level to apply when
// switching models. An explicit CLI override always wins, followed by a valid
// per-model [[models]].thinking_level, then live.DefaultThinkingLevel. When
// none of those are set, the current live.ThinkingLevel is preserved so callers
// that only seed ThinkingLevel are not cleared.
func resolveSwitchThinkingLevel(live *cli.LiveConfig, entryLevel string) agentcore.ThinkingLevel {
	var parsed agentcore.ThinkingLevel
	if lvl, err := config.ParseThinkingLevel(entryLevel); err == nil {
		parsed = agentcore.ThinkingLevel(lvl)
	}
	if next := cli.ResolveModelThinkingLevel(live.ThinkingLevelOverride, parsed, live.DefaultThinkingLevel); next != "" {
		return next
	}
	return live.ThinkingLevel
}

// RegisterLiveCommands installs the built-in action commands that need live
// runtime state. /model views or switches the active model; /help lists the
// available commands. These are instance built-ins (AddBuiltin) because their
// closures must capture live and the registry — state unreachable from an
// init()-time global registration. creds resolves the API key for "/models
// fetch" online discovery; it may be nil, which disables fetching (the static
// preset listing still works).
func RegisterLiveCommands(reg *runtime.SlashRegistry, live *cli.LiveConfig, creds *provider.CredentialStore) {
	reg.AddBuiltin(runtime.SlashCommand{
		Name:        "model",
		Description: "view or switch the active model: /model [model-id] (see /models for presets)",
		Action: func(args string) string {
			id := strings.TrimSpace(args)
			if id == "" {
				if live != nil && len(live.ConfiguredModels) > 0 {
					return FormatModelList(live, creds)
				}
				return fmt.Sprintf("model: %s (provider: %s)\nrun /models to see presets, or /model <id> to switch", live.Model, live.ProviderName)
			}
			msg, ok := SwitchModel(live, creds, id)
			if ok && live != nil && live.PrePlanHeader != nil {
				live.PrePlanHeader.OverrideModel = true
			}
			return msg
		},
	})
	reg.AddBuiltin(runtime.SlashCommand{
		Name:        "models",
		Description: "list preset providers and models (-v or <provider> shows base URL & key status; fetch queries live endpoint)",
		Action: func(args string) string {
			fetch, verbose, filter := parseModelsArgs(args)
			if fetch {
				return fetchModelCatalog(live, creds)
			}
			return presetListingWithDeps(filter, verbose, live, creds)
		},
	})
	// thinkAction views or switches the reasoning-effort level. It backs both
	// /think and its alias /effort, so the two commands share identical behavior.
	thinkAction := func(args string) string {
		lvl := strings.TrimSpace(args)
		if lvl == "" {
			cur := live.ThinkingLevel
			if cur == "" {
				cur = agentcore.ThinkingOff
			}
			return fmt.Sprintf("think: %s\nswitch with /think <off|minimal|low|medium|high|xhigh|max>", cur)
		}
		v, ok := validThinkingLevel(lvl)
		if !ok {
			return fmt.Sprintf("think: invalid level %q (want off|minimal|low|medium|high|xhigh|max)", lvl)
		}
		live.ThinkingLevel = v
		live.DefaultThinkingLevel = v
		live.ThinkingLevelOverride = ""
		if live.PrePlanHeader != nil {
			live.PrePlanHeader.OverrideThink = true
		}
		if live.OnModelSwitch != nil {
			live.OnModelSwitch(live, creds)
		}
		notice := fmt.Sprintf("think level set to %s (applies to the next turn)", v)
		if live.ConfigPath != "" {
			if err := config.UpdateString(live.ConfigPath, "thinking_level", string(v)); err != nil {
				notice += fmt.Sprintf(" (not saved: %v)", err)
			} else {
				notice += fmt.Sprintf(" (saved to %s)", live.ConfigPath)
			}
		}
		return notice
	}
	reg.AddBuiltin(runtime.SlashCommand{
		Name:         "think",
		ArgumentHint: "[off|minimal|low|medium|high|xhigh|max]",
		Description:  "view or switch the reasoning-effort level; takes effect on the next turn",
		Action:       thinkAction,
	})
	reg.AddBuiltin(runtime.SlashCommand{
		Name:         "effort",
		ArgumentHint: "[off|minimal|low|medium|high|xhigh|max]",
		Description:  "alias of /think: view or switch the reasoning-effort level",
		Action:       thinkAction,
	})
	for _, cmd := range cli.ReviewCommands {
		cmd.Action = func(string) string { return "" }
		reg.AddBuiltin(cmd)
	}
	reg.AddBuiltin(runtime.SlashCommand{
		Name:        "help",
		Description: "list available slash commands",
		Action: func(string) string {
			color := ui.Enabled()
			var b strings.Builder
			b.WriteString(ui.Colorize(color, ui.Bold, "available commands:"))
			commands := reg.List()
			ordered := make([]runtime.SlashCommand, 0, len(commands))
			for _, c := range commands {
				if c.Source == runtime.SourceBuiltin {
					ordered = append(ordered, c)
				}
			}
			for _, c := range commands {
				if c.Source != runtime.SourceBuiltin {
					ordered = append(ordered, c)
				}
			}
			for _, c := range ordered {
				b.WriteString("\n  ")
				b.WriteString(ui.Colorize(color, ui.Cyan, "/"+c.Name))
				rest := ""
				if c.ArgumentHint != "" {
					rest += " " + c.ArgumentHint
				}
				if c.Description != "" {
					rest += " - " + c.Description
				}
				rest += " (source: " + c.Tier.String() + ")"
				b.WriteString(ui.Colorize(color, ui.Dim, rest))
			}
			return b.String()
		},
	})
	// /exit, /quit, /clear, /new, /resume, /rename, /compact, /rebuild, /fork,
	// /clone, /tree, /export, /import, /copy, /session, /memory and /status are
	// intercepted by the REPL/TUI loops before slash resolution (they must return
	// from the loop, run an agent stream, or read/swap the active session/leaf —
	// none of which an Action closure can do). They are registered here only so
	// /help and autocomplete list them; their Action is never actually reached.
	for _, c := range []struct{ name, hint, desc string }{
		{"exit", "", "exit the REPL"},
		{"quit", "", "exit the REPL"},
		{"clear", "[old name]", "optionally name the current session and start a new one"},
		{"branch", "[name]", "fork the active conversation into a new session"},
		{"new", "", "alias of /clear: start a new session"},
		{"steer", "[instruction|clear]", "guide the running prompt at the next safe boundary"},
		{"resume", "[id|n|query|--all]", "resume a previous session"},
		{"rename", "<title>", "rename the current session title"},
		{"compact", "", "summarize and compact the conversation context now"},
		{"rebuild", "", "rebuild conversation context from checkpoint or compaction"},
		{"fork", "", "branch from a historical message into a new session: /fork [n]"},
		{"clone", "", "duplicate the current session into an independent branch"},
		{"tree", "", "show the session branch tree; switch active branch: /tree [n]"},
		{"rewind", "", "roll files and the conversation back to before an earlier turn: /rewind [n [--force]]"},
		{"export", "", "export the session to a file: /export [path.jsonl|path.html]"},
		{"import", "", "import a JSONL export as a new session: /import <path.jsonl>"},
		{"copy", "", "copy the most recent assistant reply to the clipboard"},
		{"session", "", "show session stats: messages, tokens, model, compactions"},
		{"memory", "", "show persistent memory and infinite-context status"},
		{"status", "", "show session status: runtime config, context, telemetry, credentials, environment"},
		{"plan", "[task|on|off|status|proceed|goal]", "toggle read-only planning (Shift+Tab) or approve a draft"},
		{"goal", "", "run autonomously toward a goal: /goal [--tokens N] <objective> | pause | resume | cancel | clear"},
		{"btw", "", "ask a quick side question without touching the main conversation: /btw <question> (bare /btw reopens the last one)"},
		{"recap", "", "summarize the current session without changing or persisting it"},
		{"dream", "[status|--dry-run]", "consolidate memory now (dedupe, merge, prune, distill); /dream --dry-run previews; /dream status shows state"},
		{"remote-control", "", "mirror this session to a phone/browser on your LAN: /remote-control [stop|status]"},
	} {
		reg.AddBuiltin(runtime.SlashCommand{
			Name:         c.name,
			ArgumentHint: c.hint,
			Description:  c.desc,
			Action:       func(string) string { return "" },
		})
	}
}

// validThinkingLevel reports whether s is one of the known reasoning-effort
// levels and returns the typed value. It mirrors the enum in agentcore so a
// /think argument can be validated without importing the config layer.
func validThinkingLevel(s string) (agentcore.ThinkingLevel, bool) {
	switch agentcore.ThinkingLevel(s) {
	case agentcore.ThinkingOff, agentcore.ThinkingMinimal, agentcore.ThinkingLow,
		agentcore.ThinkingMedium, agentcore.ThinkingHigh, agentcore.ThinkingXHigh, agentcore.ThinkingMax:
		return agentcore.ThinkingLevel(s), true
	default:
		return "", false
	}
}

func parseModelsArgs(args string) (fetch, verbose bool, filter string) {
	fields := strings.Fields(args)
	if len(fields) == 1 && fields[0] == "fetch" {
		return true, false, ""
	}
	var rest []string
	for _, f := range fields {
		if f == "-v" || f == "--verbose" {
			verbose = true
			continue
		}
		rest = append(rest, f)
	}
	return false, verbose, strings.Join(rest, " ")
}

// presetListing renders the preset provider/model catalog for /models. Kept as
// a thin wrapper for callers without live state.
func presetListing(filter string) string {
	return presetListingWithDeps(filter, false, nil, nil)
}

// presetListingWithDeps renders the preset provider/model catalog for /models.
// Default listing shows concise [set] / [not set] badges per provider; passing
// `-v` or filtering to `<provider>` expands resolved base URL, protocol, and
// credential source + masked last 4 chars (never plaintext).
func presetListingWithDeps(filter string, verbose bool, live *cli.LiveConfig, creds *provider.CredentialStore) string {
	var b strings.Builder
	b.WriteString("preset providers & models (switch with /model <id>):")
	detail := verbose || filter != ""
	shown := 0
	for _, pv := range provider.PresetProviders {
		if filter != "" && !strings.EqualFold(filter, pv.Name) {
			continue
		}
		models := provider.PresetsByProvider(pv.Name)
		if len(models) == 0 {
			continue
		}
		shown++
		b.WriteString("\n\n")
		writeProviderHeader(&b, pv.Name, pv.EnvVar, detail, live, creds)
		for _, m := range models {
			b.WriteString("\n  ")
			b.WriteString(m.ID)
			if m.DisplayName != "" {
				b.WriteString("  — ")
				b.WriteString(m.DisplayName)
			}
		}
	}
	if shown == 0 {
		if filter != "" {
			if spec, ok := provider.LookupProviderSpec(strings.ToLower(strings.TrimSpace(filter))); ok {
				b.WriteString("\n\n")
				envVar := ""
				if len(spec.EnvVars) > 0 {
					envVar = spec.EnvVars[0]
				}
				writeProviderHeader(&b, spec.Name, envVar, true, live, creds)
				b.WriteString("\n  (no built-in preset models)")
				return b.String()
			}
			return fmt.Sprintf("no preset provider named %q (try openrouter, nvidia, or ollama)", filter)
		}
		return "no presets configured"
	}
	return b.String()
}

func writeProviderHeader(b *strings.Builder, providerName, envVar string, detail bool, live *cli.LiveConfig, creds *provider.CredentialStore) {
	cred := creds.InspectBaseCredential(context.Background(), providerName, os.Getenv)
	b.WriteString(providerName)
	if cred.NotNeeded {
		b.WriteString(" (local, no API key)")
	} else if envVar != "" {
		b.WriteString(" (API key: $")
		b.WriteString(envVar)
		b.WriteString(")")
	}
	if !detail {
		if !cred.NotNeeded {
			if cred.Set {
				b.WriteString(" [set]")
			} else {
				b.WriteString(" [not set]")
			}
		}
		return
	}
	explicitURL, explicitProto := "", ""
	if live != nil && strings.EqualFold(providerName, live.ProviderName) {
		explicitURL = live.BaseURL
		explicitProto = live.Protocol
	}
	effURL, effProto := provider.EffectiveEndpoint(providerName, explicitURL, explicitProto, os.Getenv)
	if effURL == "" {
		effURL = "(none)"
	}
	if effProto == "" {
		effProto = "(unknown)"
	}
	b.WriteString("\n  base URL: ")
	b.WriteString(effURL)
	b.WriteString("\n  protocol: ")
	b.WriteString(effProto)
	b.WriteString("\n  api key: ")
	b.WriteString(formatCredentialSummary(cred))
}

func formatCredentialSummary(cred provider.CredentialInfo) string {
	if cred.NotNeeded {
		return "local, no API key"
	}
	if !cred.Set {
		return "not set"
	}
	var meta []string
	if cred.Source != "" {
		meta = append(meta, cred.Source)
	}
	if cred.MaskedKey != "" {
		meta = append(meta, cred.MaskedKey)
	}
	if len(meta) == 0 {
		return "set"
	}
	return fmt.Sprintf("set (%s)", strings.Join(meta, ", "))
}
