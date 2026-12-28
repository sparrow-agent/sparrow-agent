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
	if err := selectConnection(&o, h, changed); err != nil {
		return base, err
	}
	if o.connection == "" && !changed("model") && h.Model != "" {
		o.model = h.Model
		if entry, ok := config.LookupModel(o.models, h.Connection); ok && h.Connection != "" {
			o.model = entry.ID
		}
	}
	applySelectedModelConfig(&o, changed, os.Getenv)
	o.providerExplicit = strings.TrimSpace(o.provider) != ""
	named := o.activeModelEntry != nil && o.activeModelEntry.Connection != ""
	if named {
		e := o.activeModelEntry
		if o.provider != e.Provider || o.protocol != e.Protocol || o.baseURL != e.BaseURL {
			return base, fmt.Errorf("cannot override the route of named connection %q", e.Connection)
		}
		if !changed("api-key") || strings.TrimSpace(o.apiKey) == "" {
			o.apiKey, o.credentialRef, o.apiKeySource = "", "", ""
			if e.Credential == "" {
				_, name, err := provider.ResolveProvider(o.model, o.baseURL, o.protocol, o.provider, os.Getenv)
				if err != nil {
					return base, err
				}
				if provider.NewCredentialStore(nil).InspectCredential(nil, name, os.Getenv).Set {
					return base, fmt.Errorf("connection %q needs its own credential; refusing to inherit provider key", e.Connection)
				}
			}
		}
		if h.ID != "" && strings.HasPrefix(h.Connection, e.Connection+":") && !changed("connection") {
			_, name, err := provider.ResolveProvider(o.model, o.baseURL, o.protocol, o.provider, os.Getenv)
			if err != nil {
				return base, err
			}
			if strings.TrimRight(h.BaseURL, "/") != strings.TrimRight(e.BaseURL, "/") || h.Provider != name || h.Protocol != o.protocol {
				return base, fmt.Errorf("connection endpoint changed; confirm with --connection %s", e.Connection)
			}
		}
	}
	if !changed("thinking-level") && h.ThinkingLevel != "" && (!named || h.Connection == o.activeModelEntry.ID) {
		o.thinkingLevel = h.ThinkingLevel
	}

	// A CLI model with its own catalog entry selects that entire connection.
	// A transcript is not authority to redirect a key to an arbitrary URL.
	if !named && !changed("provider") && !(changed("model") && o.entryScoped) {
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
			// A saved provider can be the result of model inference.
			o.providerExplicit = o.providerExplicit && strings.EqualFold(o.provider, h.Provider)
			o.provider = h.Provider
			// Generic wire drivers are selected by protocol, not a named
			// registry entry (in particular openai/resp_api).
			if (h.Provider == "openai" || h.Provider == "anthropic") && o.protocol != "" ||
				(h.Provider == "ollama" && strings.HasPrefix(o.model, "ollama/")) {
				o.provider = ""
				o.providerExplicit = false
			}
		}
	}
	if !named && h.ID != "" && !changed("api-key") {
		if err := scopeResumeCredentials(base, &o, changed); err != nil {
			return base, err
		}
	}
	resolveStartupCredentials(&o, changed, w)
	if named && changed("api-key") && o.apiKey != "" {
		// A CLI key supplied for this connection is scoped to its endpoint.
		o.activeCredential = o.activeModelEntry.ID
	}
	if named && o.activeModelEntry.Credential != "" && strings.TrimSpace(o.apiKey) == "" {
		return base, fmt.Errorf("credential unavailable for connection %q", o.activeModelEntry.Connection)
	}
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
		live.ProviderExplicit = o.providerExplicit
		live.BaseURL, live.Protocol = o.baseURL, o.protocol
		live.ActiveModelEntry, live.EntryScoped = o.activeModelEntry, o.entryScoped
		live.ConfiguredModels = o.models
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

// selectConnection resolves stable selectors before the normal catalog lookup.
// Session selectors restore their own route, never the previous live route.
func selectConnection(o *cliOptions, h session.SessionHeader, changed func(string) bool) error {
	c := o.connectionConfig
	name, model := o.connection, o.model
	if changed("connection") && name == "" {
		return fmt.Errorf("empty --connection")
	}
	if name == "" && h.ID == "" {
		name = c.Connection
	}
	if !changed("model") && h.Model != "" {
		model = h.Model
	}
	if name == "" && h.ID != "" && !changed("model") {
		if n, m, ok := strings.Cut(h.Connection, ":"); ok {
			if _, found := c.Connections[n]; found {
				name, model = n, m
			} else if _, legacy := config.LookupModel(o.models, h.Connection); !legacy && h.BaseURL != "" {
				return fmt.Errorf("saved connection %q is unavailable", n)
			}
		}
	}
	if n, m, ok := strings.Cut(model, ":"); ok {
		if _, found := c.Connections[n]; found {
			if name != "" && n != name && (changed("model") || !changed("connection")) {
				return fmt.Errorf("conflicting connection selectors")
			}
			if name == "" {
				name = n
			}
			model = m
		}
	}
	if name != "" {
		conn, ok := c.Connections[name]
		if !ok {
			return fmt.Errorf("unknown connection %q", name)
		}
		if !changed("model") && h.ID == "" && conn.Model != "" && c.Model == "" {
			model = conn.Model
		}
	}
	if len(c.Connections) > 0 || c.Connection != "" || len(c.Models) > 0 {
		entries, err := c.ConnectionModels(model)
		if err != nil {
			return err
		}
		o.models = config.NormalizeModels(entries)
		if name == "" && h.ID == "" {
			if _, ok := config.LookupModel(o.models, model); !ok {
				for _, m := range c.Models {
					if m.Connection != "" && m.ID == model {
						if name != "" && m.Connection != name {
							return fmt.Errorf("multiple connections for model %q; use --connection", model)
						}
						name = m.Connection
					}
				}
			}
		}
	}
	if name != "" {
		id := name + ":" + model
		entry, ok := config.LookupModel(o.models, id)
		if !ok || entry.Connection != name {
			return fmt.Errorf("missing or ambiguous model for connection %q", name)
		}
		o.connection, o.model = name, id
		if !changed("model") && h.ID == "" && !changed("connection") {
			o.defaultModel = id
		}
	}
	return nil
}
