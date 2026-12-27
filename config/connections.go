package config

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// Connection binds an endpoint to its own named credential. No model or
// top-level key is inherited when expanding a named connection.
type Connection struct {
	Provider   string `toml:"provider,omitempty" json:"provider,omitempty"`
	BaseURL    string `toml:"base_url,omitempty" json:"baseUrl,omitempty"`
	Protocol   string `toml:"protocol,omitempty" json:"protocol,omitempty"`
	Credential string `toml:"credential,omitempty" json:"credential,omitempty"`
	Model      string `toml:"model,omitempty" json:"model,omitempty"`
}

var connectionName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func (m ModelEntry) ValidateOutput() error {
	if m.MaxOutputTokens < 0 {
		return fmt.Errorf("max_output_tokens cannot be negative")
	}
	switch m.ServiceTier {
	case "", "auto", "default", "flex", "priority", "scale":
		return nil
	}
	return fmt.Errorf("invalid service_tier")
}

func (m ModelEntry) RequestModel() string {
	if m.WireID != "" {
		return m.WireID
	}
	return m.ID
}

// ConnectionModels projects a catalog for the CLI. The stable selector is
// name:model while RequestModel returns the unqualified wire ID. An optional
// additional model is used for --model or a resumed ad-hoc selection.
func (c Config) ConnectionModels(additional string) ([]ModelEntry, error) {
	if c.Connection != "" {
		if _, ok := c.Connections[c.Connection]; !ok {
			return nil, fmt.Errorf("unknown connection %q", c.Connection)
		}
	}
	var out []ModelEntry
	for _, m := range c.Models {
		if m.Connection == "" {
			if prefix, _, ok := strings.Cut(m.ID, ":"); ok {
				if _, collision := c.Connections[prefix]; collision {
					return nil, fmt.Errorf("ambiguous model selector %q", m.ID)
				}
			}
			out = append(out, m)
			continue
		}
		if _, ok := c.Connections[m.Connection]; !ok {
			return nil, fmt.Errorf("unknown connection %q", m.Connection)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Connections)) {
		conn := c.Connections[name]
		if !connectionName.MatchString(name) {
			return nil, fmt.Errorf("invalid connection name %q", name)
		}
		if conn.Provider != "" {
			if _, ok := provider.LookupProviderSpec(conn.Provider); !ok {
				return nil, fmt.Errorf("connection %q has unknown provider", name)
			}
		}
		if conn.BaseURL != "" {
			u, err := url.Parse(conn.BaseURL)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				return nil, fmt.Errorf("connection %q requires an HTTP(S) base_url without credentials, query or fragment", name)
			}
		} else if conn.Provider == "" {
			return nil, fmt.Errorf("connection %q requires base_url or provider", name)
		}
		if conn.Protocol == "" && conn.Provider == "" {
			conn.Protocol = "openai"
		}
		if _, err := provider.NormalizeProtocol(conn.Protocol); err != nil {
			return nil, fmt.Errorf("connection %q: %w", name, err)
		}
		// Explicit per-connection entries take precedence over shared model settings.
		seen := map[string]bool{}
		add := func(m ModelEntry) {
			id := strings.TrimSpace(m.ID)
			if id == "" || seen[id] || strings.HasPrefix(id, name+":") {
				return
			}
			seen[id] = true
			m.ID, m.WireID, m.Connection = name+":"+id, id, name
			m.Provider, m.Protocol, m.BaseURL, m.Credential = conn.Provider, conn.Protocol, conn.BaseURL, conn.Credential
			if m.Label != "" {
				m.Label = name + " · " + m.Label
			}
			out = append(out, m)
		}
		for _, m := range c.Models {
			if m.Connection == name {
				add(m)
			}
		}
		for _, m := range c.Models {
			if m.Connection == "" {
				add(m)
			}
		}
		for _, id := range []string{conn.Model, c.Model, additional} {
			if prefix, _, ok := strings.Cut(id, ":"); ok {
				if _, named := c.Connections[prefix]; named {
					continue
				}
			}
			add(ModelEntry{ID: id})
		}
	}
	return out, nil
}
