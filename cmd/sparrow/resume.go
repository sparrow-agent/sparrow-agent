package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

// resolveSessionOptions always starts from the launch flags and file defaults,
// never from the previous session's resolved provider or secrets.
func resolveSessionOptions(base cliOptions, h session.SessionHeader, changed func(string) bool, w io.Writer) (cliOptions, error) {
	o := base
	if !changed("model") && h.Model != "" {
		o.model = h.Model
		if entry, ok := config.LookupModel(o.models, h.Connection); ok && h.Connection != "" {
			o.model = entry.ID
		}
	}
	applySelectedModelConfig(&o, changed, os.Getenv)
	if !changed("thinking-level") && h.ThinkingLevel != "" {
		o.thinkingLevel = h.ThinkingLevel
	}

	// A CLI model with its own catalog entry selects that entire connection.
	// A transcript is not authority to redirect a key to an arbitrary URL.
	if !changed("provider") && !(changed("model") && o.entryScoped) {
		if h.BaseURL != "" && !changed("base-url") {
			if strings.TrimRight(h.BaseURL, "/") != strings.TrimRight(o.baseURL, "/") {
				return base, fmt.Errorf("saved session endpoint differs from configuration; confirm the endpoint with --base-url and its key with --api-key")
			}
			o.baseURL = h.BaseURL
		}
		if h.Protocol != "" && !changed("protocol") {
			o.protocol = h.Protocol
		}
		if h.Provider != "" && !changed("protocol") {
			o.provider = h.Provider
			// Generic wire drivers are selected by protocol, not a named
			// registry entry (in particular openai/resp_api).
			if (h.Provider == "openai" || h.Provider == "anthropic") && o.protocol != "" ||
				(h.Provider == "ollama" && strings.HasPrefix(o.model, "ollama/")) {
				o.provider = ""
			}
		}
	}
	if h.ID != "" && !changed("api-key") {
		if err := scopeResumeCredentials(base, &o, changed); err != nil {
			return base, err
		}
	}
	resolveStartupCredentials(&o, changed, w)
	return o, nil
}

// Compare against the selected catalog route even when the model relies
// on an environment key. A top-level key explicitly bound to another
// gateway must not follow the selected model.
func scopeResumeCredentials(base cliOptions, o *cliOptions, changed func(string) bool) error {
	_, target, err := provider.ResolveProvider(o.model, o.baseURL, o.protocol, o.provider, os.Getenv)
	if err != nil {
		return err
	}
	configuredURL := base.defaultBaseURL
	if changed("base-url") {
		configuredURL = base.configuredBaseURL
	}
	model, protocol, configuredProvider := base.model, base.defaultProtocol, base.provider
	if o.activeModelEntry != nil {
		if o.activeCredential == "" && configuredURL != "" && strings.TrimRight(configuredURL, "/") != strings.TrimRight(o.baseURL, "/") {
			o.apiKey, o.apiKeySource, o.credentialRef = "", "", ""
		}
		model = o.activeModelEntry.ID
		configuredProvider, configuredURL, protocol = cli.EffectiveEntryRouting(*o.activeModelEntry, configuredURL, protocol, os.Getenv)
	}
	_, source, sourceErr := provider.ResolveProvider(model, configuredURL, protocol, configuredProvider, os.Getenv)
	if sourceErr == nil && source == target && strings.TrimRight(configuredURL, "/") == strings.TrimRight(o.baseURL, "/") {
		return nil
	}
	o.apiKey, o.credentialRef, o.activeCredential, o.apiKeySource = "", "", "", ""
	// The ordinary credential store also consults the environment. Reject an
	// unbound custom gateway before creating a parent or child client.
	if o.baseURL != "" && provider.NewCredentialStore(nil).InspectCredential(nil, target, os.Getenv).Set {
		return fmt.Errorf("cannot forward an environment key to a different endpoint; provide --api-key for the selected endpoint")
	}
	return nil
}

// resumeLive rebinds the objects captured by slash commands only after every
// fallible lookup has succeeded. A failed /resume leaves the current run intact.
func resumeLive(base cliOptions, changed func(string) bool, w io.Writer) cli.ResumeFunc {
	return func(h session.SessionHeader, live *cli.LiveConfig, creds *provider.CredentialStore) error {
		o, err := resolveSessionOptions(base, h, changed, w)
		if err != nil {
			return err
		}
		p, name, err := provider.ResolveProvider(o.model, o.baseURL, o.protocol, o.provider, os.Getenv)
		if err != nil {
			return err
		}
		thinking, def, override, err := resolveInteractiveThinking(&o)
		if err != nil {
			return err
		}
		if changed("api-key") && (name != live.ProviderName || o.baseURL != live.BaseURL) {
			return fmt.Errorf("cannot reuse --api-key on a different connection; restart with the target endpoint and key")
		}
		live.Model = provider.ResolvedModelID(p, name, o.model)
		live.Provider, live.ProviderName = p, name
		live.BaseURL, live.Protocol = o.baseURL, o.protocol
		live.ActiveModelEntry, live.EntryScoped = o.activeModelEntry, o.entryScoped
		live.ActiveCredential = o.activeCredential
		live.ThinkingLevel, live.DefaultThinkingLevel, live.ThinkingLevelOverride = thinking, def, override
		live.ContextWindow = cli.ResolveContextWindow(o.contextWindowOverride, o.entryContextWindow, name, live.Model, o.defaultContextWindow)
		live.FetchedModels, live.FetchedAt = nil, time.Time{}
		creds.ResetOverrides()
		if o.activeCredential != "" {
			creds.SetActiveOverride(name, o.apiKey, o.apiKeySource)
		} else {
			creds.SetOverrideWithSource(name, o.apiKey, o.apiKeySource)
		}
		if live.OnModelSwitch != nil {
			live.OnModelSwitch(live, creds)
		}
		return nil
	}
}
