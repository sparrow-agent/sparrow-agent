package cli

import (
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// HookModelSettingsFromLive adapts the session's mutable LiveConfig into a
// per-evaluation callback so /model and /think switches apply to the next hook
// evaluation rather than being pinned at session startup.
func HookModelSettingsFromLive(live *LiveConfig, creds *provider.CredentialStore, tools []agentcore.AgentTool, cwd string) func() run.HookModelSettings {
	return func() run.HookModelSettings {
		if live == nil {
			return run.HookModelSettings{ProjectDir: cwd, Tools: tools}
		}
		settings := run.HookModelSettings{
			Model:         live.Model,
			ProviderName:  live.ProviderName,
			Provider:      live.Provider,
			ContextWindow: live.ContextWindow,
			ProjectDir:    cwd,
			Tools:         tools,
		}
		if creds != nil {
			settings.GetAPIKey = creds.GetAPIKey
		}
		if live.ActiveModelEntry != nil {
			settings.MaxOutputTokens = live.ActiveModelEntry.MaxOutputTokens
			settings.ServiceTier = live.ActiveModelEntry.ServiceTier
		}
		return settings
	}
}
