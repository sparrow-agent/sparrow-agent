package run

import (
	"strconv"
	"strings"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/swarm"
)

// resolveMaxWorkers applies SPARROW_MAX_SUBAGENTS env > [swarm].max_workers >
// DefaultMaxSubagents, floored at 1.
func resolveMaxWorkers(getenv func(string) string, cfgMax int) int {
	if getenv != nil {
		if v := strings.TrimSpace(getenv("SPARROW_MAX_SUBAGENTS")); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				if n < 1 {
					return 1
				}
				return n
			}
		}
	}
	if cfgMax > 0 {
		return cfgMax
	}
	return runtime.DefaultMaxSubagents
}

// buildTaskRunConfig builds a task child RunConfig honoring optional per-call
// model overrides while keeping the subagentRuntimeConfig's live-inherited
// tools, approval/hook seams, compaction settings, Bash cleanup and usage hook.
func (c *subagentRuntimeConfig) buildTaskRunConfig(cwd string, policy ToolPolicy, req runtime.SubAgentModelRequest, resolver *swarm.LLMResolver) (runtime.RunConfig, error) {
	modelEmpty := strings.TrimSpace(req.Model) == "" || strings.EqualFold(strings.TrimSpace(req.Model), "inherit") || strings.EqualFold(strings.TrimSpace(req.Model), "auto")
	plainInherit := modelEmpty && strings.TrimSpace(req.Connection) == "" && strings.TrimSpace(req.Provider) == "" && strings.TrimSpace(req.ThinkingLevel) == ""
	if plainInherit || resolver == nil {
		return c.buildRunConfig(cwd, policy), nil
	}
	res, err := resolver.Resolve(swarm.ModelRequest{
		Model:         req.Model,
		Provider:      req.Provider,
		Connection:    req.Connection,
		ThinkingLevel: req.ThinkingLevel,
	})
	if err != nil {
		return runtime.RunConfig{}, err
	}
	cfg := c.buildRunConfig(cwd, policy)
	if modelEmpty && strings.TrimSpace(req.Connection) == "" && strings.TrimSpace(req.Provider) == "" {
		// Only thinking_level was overridden; keep everything else inherited.
		cfg.ThinkingLevel = res.ThinkingLevel
		return cfg, nil
	}
	cfg.Model = res.Model
	cfg.Provider = res.ProviderName
	cfg.ThinkingLevel = res.ThinkingLevel
	if res.Stream != nil {
		cfg.Stream = res.Stream
	}
	cfg.APIKey = ""
	if res.GetAPIKey != nil {
		cfg.GetAPIKey = res.GetAPIKey
	}
	if res.ContextWindow > 0 {
		cfg.ContextWindow = res.ContextWindow
	}
	cfg.Temperature, cfg.TopP = entrySamplingParams(res.Entry, res.ThinkingLevel)
	return cfg, nil
}

func entrySamplingParams(entry *pubconfig.ModelEntry, thinking agentcore.ThinkingLevel) (*float64, *float64) {
	if entry == nil {
		return nil, nil
	}
	sp, ok := entry.ResolveSamplingParams(string(thinking))
	if !ok {
		return nil, nil
	}
	return cleanFloat(sp.Temperature), cleanFloat(sp.TopP)
}

func cleanFloat(v *float64) *float64 {
	if v == nil {
		return nil
	}
	f := *v
	return &f
}
