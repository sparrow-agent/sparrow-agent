package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

type resolvedModelSettings struct {
	contextWindow int
	compaction    compaction.CompactionSettings
	temperature   *float64
	topP          *float64
	imageLimits   *config.ImageInputLimits
}

func cloneModelEntryPtr(e *config.ModelEntry) *config.ModelEntry {
	if e == nil {
		return nil
	}
	return cloneModelEntry(*e)
}

func cloneModelEntry(e config.ModelEntry) *config.ModelEntry {
	cp := e
	if e.Tags != nil {
		cp.Tags = append([]string(nil), e.Tags...)
	}
	if e.SamplingParamsByThinkingLevel != nil {
		cp.SamplingParamsByThinkingLevel = make(map[string]config.SamplingParams, len(e.SamplingParamsByThinkingLevel))
		for k, sp := range e.SamplingParamsByThinkingLevel {
			cp.SamplingParamsByThinkingLevel[k] = config.SamplingParams{
				Temperature: cloneFloatPtr(sp.Temperature),
				TopP:        cloneFloatPtr(sp.TopP),
			}
		}
	}
	if e.Compaction != nil {
		c := *e.Compaction
		cp.Compaction = &c
	}
	if e.ImageLimits != nil {
		l := *e.ImageLimits
		cp.ImageLimits = &l
	}
	return &cp
}

func cloneAppConfig(cfg config.Config) *config.Config {
	cp := cfg
	if cfg.AllowedTools != nil {
		cp.AllowedTools = append([]string(nil), cfg.AllowedTools...)
	}
	if cfg.DisallowedTools != nil {
		cp.DisallowedTools = append([]string(nil), cfg.DisallowedTools...)
	}
	if cfg.Prompts != nil {
		cp.Prompts = append([]string(nil), cfg.Prompts...)
	}
	if cfg.DisabledPlugins != nil {
		cp.DisabledPlugins = append([]string(nil), cfg.DisabledPlugins...)
	}
	if cfg.Models != nil {
		cp.Models = make([]config.ModelEntry, len(cfg.Models))
		for i, m := range cfg.Models {
			cp.Models[i] = *cloneModelEntry(m)
		}
	}
	return &cp
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneImageLimits(l *config.ImageInputLimits) *config.ImageInputLimits {
	if l == nil {
		return nil
	}
	cp := *l
	return &cp
}

func hasActiveImageLimits(l *config.ImageInputLimits) bool {
	return l != nil && (l.MaxWidthPx > 0 || l.MaxHeightPx > 0 || l.MaxBytes > 0)
}

func applyConfigDefaults(c *sessionConfig, defaultBaseURL, defaultProtocol string) {
	if c.appCfg != nil {
		if !c.modelSet {
			if defModel := c.appCfg.DefaultModelID(); defModel != "" {
				c.model = defModel
			}
		}
		if !c.providerSet && c.provider == "" && strings.TrimSpace(c.appCfg.Provider) != "" {
			c.provider = strings.TrimSpace(c.appCfg.Provider)
		}
		if !c.baseURLSet && strings.TrimSpace(c.appCfg.BaseURL) != "" {
			c.baseURL = strings.TrimSpace(c.appCfg.BaseURL)
		}
		if !c.protocolSet && strings.TrimSpace(c.appCfg.Protocol) != "" {
			c.protocol = strings.TrimSpace(c.appCfg.Protocol)
		}
		if c.apiKey == "" && strings.TrimSpace(c.appCfg.APIKey) != "" {
			c.apiKey = c.appCfg.APIKey
		}
		if !c.thinkingSet && strings.TrimSpace(c.appCfg.ThinkingLevel) != "" {
			c.thinking = strings.TrimSpace(c.appCfg.ThinkingLevel)
		}
		if !c.systemPromptSet && c.appCfg.SystemPrompt != "" {
			c.systemPrompt = c.appCfg.SystemPrompt
			c.systemPromptSet = true
		}
		if !c.noTools && c.appCfg.NoTools {
			c.noTools = true
		}
		if len(c.allowedTools) == 0 && len(c.appCfg.AllowedTools) > 0 {
			c.allowedTools = append([]string(nil), c.appCfg.AllowedTools...)
		}
		if len(c.disallowedTools) == 0 && len(c.appCfg.DisallowedTools) > 0 {
			c.disallowedTools = append([]string(nil), c.appCfg.DisallowedTools...)
		}
	}

	// Determine the initial routing entry ONLY from explicit WithModelConfig,
	// user-declared appCfg.Models, or catalog entries with custom endpoints.
	// Built-in presets and discovered entries must never override top-level
	// gateway BaseURL/Provider defaults.
	entry := resolveRoutingEntry(c.modelEntry, c.appCfg, c.catalog, c.provider, c.model)
	if entry != nil {
		if !c.modelSet && strings.TrimSpace(entry.ID) != "" && c.appCfg == nil {
			c.model = strings.TrimSpace(entry.ID)
		}
		// Apply the single source of truth for per-entry routing:
		//   - explicit entry.Provider uses only entry.BaseURL/entry.Protocol (never
		//     inherits conflicting top-level gateway defaults);
		//   - explicit entry.BaseURL/entry.Protocol overrides top-level defaults;
		//   - built-in IDs with no explicit endpoint keep built-in routing.
		entryProv, entryBaseURL, entryProtocol := cli.EffectiveEntryRouting(*entry, defaultBaseURL, defaultProtocol, os.Getenv)
		if !c.providerSet {
			c.provider = entryProv
		}
		if !c.baseURLSet {
			c.baseURL = entryBaseURL
		}
		if !c.protocolSet {
			c.protocol = entryProtocol
		}
		if !c.thinkingSet && strings.TrimSpace(entry.ThinkingLevel) != "" {
			c.thinking = strings.TrimSpace(entry.ThinkingLevel)
		}
	}
	if !c.thinkingSet && c.modelEntry != nil &&
		(strings.TrimSpace(c.modelEntry.ID) == "" || strings.TrimSpace(c.modelEntry.ID) == strings.TrimSpace(c.model)) &&
		strings.TrimSpace(c.modelEntry.ThinkingLevel) != "" {
		c.thinking = strings.TrimSpace(c.modelEntry.ThinkingLevel)
	}
}

func modelAliasFor(raw, resolved string) string {
	r := strings.TrimSpace(raw)
	if r == "" || r == strings.TrimSpace(resolved) {
		return ""
	}
	return r
}

func lookupAppModelEntry(appCfg *config.Config, provName, model string) *config.ModelEntry {
	if appCfg == nil || len(appCfg.Models) == 0 {
		return nil
	}
	targetID := strings.TrimSpace(model)
	if targetID == "" {
		return nil
	}
	targetProv := strings.ToLower(strings.TrimSpace(provName))
	if targetProv != "" {
		for _, m := range appCfg.Models {
			if strings.TrimSpace(m.ID) == targetID && strings.ToLower(strings.TrimSpace(m.Provider)) == targetProv {
				return cloneModelEntry(m)
			}
		}
	}
	for _, m := range appCfg.Models {
		if strings.TrimSpace(m.ID) == targetID {
			return cloneModelEntry(m)
		}
	}
	return nil
}

func lookupCatalogEntry(catalog *config.Catalog, provName, model string) (config.ModelEntry, bool) {
	if catalog == nil {
		return config.ModelEntry{}, false
	}
	if e, ok := catalog.Lookup(provName, model); ok {
		return e, true
	}
	return catalog.Lookup("", model)
}

func lookupCatalogEntryForAlias(catalog *config.Catalog, provName, alias string) (config.ModelEntry, bool) {
	if catalog == nil {
		return config.ModelEntry{}, false
	}
	if e, ok := catalog.Lookup(provName, alias); ok {
		return e, true
	}
	if e, ok := catalog.Lookup("", alias); ok {
		entryProv := strings.TrimSpace(e.Provider)
		if strings.TrimSpace(provName) == "" || entryProv == "" || strings.EqualFold(entryProv, strings.TrimSpace(provName)) {
			return e, true
		}
	}
	return config.ModelEntry{}, false
}

func mergeModelEntryOverlay(high, low config.ModelEntry) *config.ModelEntry {
	out := cloneModelEntry(high)
	highProv := strings.TrimSpace(high.Provider)
	lowProv := strings.TrimSpace(low.Provider)
	if highProv == "" {
		out.Provider = low.Provider
		if strings.TrimSpace(out.BaseURL) == "" {
			out.BaseURL = low.BaseURL
		}
		if strings.TrimSpace(out.Protocol) == "" {
			out.Protocol = low.Protocol
		}
	} else if strings.EqualFold(highProv, lowProv) {
		if strings.TrimSpace(out.BaseURL) == "" {
			out.BaseURL = low.BaseURL
		}
		if strings.TrimSpace(out.Protocol) == "" {
			out.Protocol = low.Protocol
		}
	}
	if strings.TrimSpace(out.Label) == "" {
		out.Label = low.Label
	}
	if strings.TrimSpace(out.Badge) == "" {
		out.Badge = low.Badge
	}
	if len(out.Tags) == 0 && len(low.Tags) > 0 {
		out.Tags = append([]string(nil), low.Tags...)
	}
	if out.Rank == 0 && low.Rank != 0 {
		out.Rank = low.Rank
	}
	if strings.TrimSpace(out.Credential) == "" {
		out.Credential = low.Credential
	}
	if strings.TrimSpace(out.ThinkingLevel) == "" {
		out.ThinkingLevel = low.ThinkingLevel
	}
	if !out.ContextWindow.Set && low.ContextWindow.Set {
		out.ContextWindow = low.ContextWindow
	}
	if len(out.SamplingParamsByThinkingLevel) == 0 && len(low.SamplingParamsByThinkingLevel) > 0 {
		out.SamplingParamsByThinkingLevel = cloneModelEntry(low).SamplingParamsByThinkingLevel
	}
	if out.Compaction == nil && low.Compaction != nil {
		c := *low.Compaction
		out.Compaction = &c
	}
	if out.ImageLimits == nil && low.ImageLimits != nil {
		l := *low.ImageLimits
		out.ImageLimits = &l
	}
	return out
}

// resolveRoutingEntry returns a ModelEntry eligible to override routing
// (Provider/BaseURL/Protocol): merges explicit WithModelConfig fields over any
// matching user-declared appCfg.Models entry (or custom-endpoint catalog entry).
// When explicit carries no routing fields and no base routing entry exists, it
// returns nil so top-level gateway defaults are preserved; built-in presets and
// discovered entries never clobber a user's top-level gateway configuration.
func resolveRoutingEntry(explicit *config.ModelEntry, appCfg *config.Config, catalog *config.Catalog, provName, model string) *config.ModelEntry {
	base := lookupAppModelEntry(appCfg, provName, model)
	if base == nil && catalog != nil {
		if e, ok := lookupCatalogEntry(catalog, provName, model); ok &&
			(strings.TrimSpace(e.BaseURL) != "" || strings.TrimSpace(e.Protocol) != "") {
			base = cloneModelEntry(e)
		}
	}

	if explicit != nil && (strings.TrimSpace(explicit.ID) == "" || strings.TrimSpace(explicit.ID) == strings.TrimSpace(model)) {
		explicitHasRouting := strings.TrimSpace(explicit.Provider) != "" ||
			strings.TrimSpace(explicit.BaseURL) != "" ||
			strings.TrimSpace(explicit.Protocol) != ""
		if base != nil {
			return mergeModelEntryOverlay(*explicit, *base)
		}
		if explicitHasRouting {
			return cloneModelEntry(*explicit)
		}
		return nil
	}
	return base
}

func resolveRoutingEntryWithAlias(explicit *config.ModelEntry, appCfg *config.Config, catalog *config.Catalog, provName, resolvedModel, rawAlias string) *config.ModelEntry {
	trimmedAlias := strings.TrimSpace(rawAlias)
	trimmedModel := strings.TrimSpace(resolvedModel)
	if trimmedAlias == "" || trimmedAlias == trimmedModel {
		return resolveRoutingEntry(explicit, appCfg, catalog, provName, resolvedModel)
	}

	base := lookupAppModelEntry(appCfg, provName, trimmedAlias)
	if base == nil && catalog != nil {
		if e, ok := lookupCatalogEntryForAlias(catalog, provName, trimmedAlias); ok &&
			(strings.TrimSpace(e.BaseURL) != "" || strings.TrimSpace(e.Protocol) != "") {
			base = cloneModelEntry(e)
		}
	}
	if base == nil {
		base = lookupAppModelEntry(appCfg, provName, resolvedModel)
	}
	if base == nil && catalog != nil {
		if e, ok := lookupCatalogEntry(catalog, provName, resolvedModel); ok &&
			(strings.TrimSpace(e.BaseURL) != "" || strings.TrimSpace(e.Protocol) != "") {
			base = cloneModelEntry(e)
		}
	}

	if explicit != nil {
		explicitID := strings.TrimSpace(explicit.ID)
		if explicitID == "" || explicitID == trimmedAlias || explicitID == trimmedModel {
			explicitHasRouting := strings.TrimSpace(explicit.Provider) != "" ||
				strings.TrimSpace(explicit.BaseURL) != "" ||
				strings.TrimSpace(explicit.Protocol) != ""
			if base != nil {
				return mergeModelEntryOverlay(*explicit, *base)
			}
			if explicitHasRouting {
				return cloneModelEntry(*explicit)
			}
			return nil
		}
	}
	return base
}

func resolveActiveModelEntry(explicit *config.ModelEntry, catalog *config.Catalog, provName, model string) *config.ModelEntry {
	var looked *config.ModelEntry
	if catalog != nil {
		if e, ok := lookupCatalogEntry(catalog, provName, model); ok {
			looked = &e
		}
	}
	if explicit != nil && (strings.TrimSpace(explicit.ID) == "" || strings.TrimSpace(explicit.ID) == strings.TrimSpace(model)) {
		if looked != nil {
			return mergeModelEntryOverlay(*explicit, *looked)
		}
		return cloneModelEntry(*explicit)
	}
	if looked != nil {
		return cloneModelEntry(*looked)
	}
	return nil
}

func resolveActiveModelEntryWithAlias(explicit *config.ModelEntry, appCfg *config.Config, catalog *config.Catalog, provName, resolvedModel, rawAlias string) *config.ModelEntry {
	trimmedAlias := strings.TrimSpace(rawAlias)
	trimmedModel := strings.TrimSpace(resolvedModel)
	if trimmedAlias == "" || trimmedAlias == trimmedModel {
		return resolveActiveModelEntry(explicit, catalog, provName, resolvedModel)
	}

	// Prefer alias-specific user entries over canonical catalog entries so
	// built-in presets (e.g. "claude-fable-5-2") cannot shadow a user-declared
	// alias entry (e.g. "anthropic").
	base := lookupAppModelEntry(appCfg, provName, trimmedAlias)
	if base == nil && catalog != nil {
		if e, ok := lookupCatalogEntryForAlias(catalog, provName, trimmedAlias); ok {
			base = cloneModelEntry(e)
		}
	}
	explicitMatchesAlias := explicit != nil && strings.TrimSpace(explicit.ID) == trimmedAlias
	if base == nil && !explicitMatchesAlias && catalog != nil {
		if e, ok := lookupCatalogEntry(catalog, provName, resolvedModel); ok {
			base = cloneModelEntry(e)
		}
	}
	if explicit != nil {
		explicitID := strings.TrimSpace(explicit.ID)
		if explicitID == "" || explicitID == trimmedAlias || explicitID == trimmedModel {
			if base != nil {
				return mergeModelEntryOverlay(*explicit, *base)
			}
			return cloneModelEntry(*explicit)
		}
	}
	return base
}

func resolveEffectiveModelSettings(
	entry *config.ModelEntry,
	appCfg *config.Config,
	provName, model string,
	thinking agentcore.ThinkingLevel,
	explicitWindow int,
	explicitWindowSet bool,
) resolvedModelSettings {
	entryWindow := 0
	if entry != nil {
		if w, err := entry.ContextWindow.ResolveContextWindow(); err == nil && w > 0 {
			entryWindow = w
		}
	}
	defaultWindow := 0
	if appCfg != nil {
		if w, err := appCfg.ContextWindow.ResolveContextWindow(); err == nil && w > 0 {
			defaultWindow = w
		}
	}

	window := explicitWindow
	if !explicitWindowSet {
		window = cli.ResolveContextWindow(0, entryWindow, provName, model, defaultWindow)
	}

	// CompactionBudget precedence:
	//   [[models]].compaction > global [compaction]/[checkpoint] > built-in default
	comp := compaction.DefaultCompactionSettings
	if appCfg != nil {
		if mc, err := config.ResolveTokenBudget("compaction.max_context", appCfg.Compaction.MaxContext); err == nil && mc.IsSet() {
			if tok := mc.Resolve(window); tok > 0 {
				comp.MaxContext = tok
			}
		}
		if rv, err := config.ResolveTokenBudget("checkpoint.reserved", appCfg.Checkpoint.Reserved); err == nil && rv.IsSet() {
			if tok := rv.Resolve(window); tok > 0 {
				comp.ReserveTokens = tok
			}
		}
	}
	if entry != nil && entry.Compaction != nil {
		if mc, err := config.ResolveTokenBudget("model.compaction.max_context", entry.Compaction.MaxContext); err == nil && mc.IsSet() {
			if tok := mc.Resolve(window); tok > 0 {
				comp.MaxContext = tok
			}
		}
		if rv, err := config.ResolveTokenBudget("model.compaction.reserved", entry.Compaction.Reserved); err == nil && rv.IsSet() {
			if tok := rv.Resolve(window); tok > 0 {
				comp.ReserveTokens = tok
			}
		}
	}

	var temp, topP *float64
	var imgLimits *config.ImageInputLimits
	if entry != nil {
		if sp, ok := entry.ResolveSamplingParams(string(thinking)); ok {
			temp = cloneFloatPtr(sp.Temperature)
			topP = cloneFloatPtr(sp.TopP)
		}
		imgLimits = cloneImageLimits(entry.ImageLimits)
	}

	return resolvedModelSettings{
		contextWindow: window,
		compaction:    comp,
		temperature:   temp,
		topP:          topP,
		imageLimits:   imgLimits,
	}
}

// wrapStreamWithImageLimits returns a StreamFn that enforces limits on outbound
// in-memory copies of message images without mutating agentCtx.Messages or
// persisted JSONL history. Zero/nil limits return base directly (zero cost).
func wrapStreamWithImageLimits(base provider.StreamFn, limits *config.ImageInputLimits) provider.StreamFn {
	if base == nil || !hasActiveImageLimits(limits) {
		return base
	}
	lim := *limits
	return func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		scaledMsgs, err := scaleOutboundMessages(llm.Messages, lim)
		if err != nil {
			return nil, err
		}
		llm.Messages = scaledMsgs
		return base(ctx, model, llm, cfg)
	}
}

func scaleOutboundMessages(msgs agentcore.MessageList, lim config.ImageInputLimits) (agentcore.MessageList, error) {
	if len(msgs) == 0 {
		return msgs, nil
	}
	var out agentcore.MessageList
	for i, m := range msgs {
		var (
			nextMsg agentcore.Message
			changed bool
			err     error
		)
		switch msg := m.(type) {
		case agentcore.UserMessage:
			var content agentcore.ContentList
			content, changed, err = scaleContentList(msg.Content, lim)
			if changed {
				cp := msg
				cp.Content = content
				nextMsg = cp
			}
		case agentcore.ToolResultMessage:
			var content agentcore.ContentList
			content, changed, err = scaleContentList(msg.Content, lim)
			if changed {
				cp := msg
				cp.Content = content
				nextMsg = cp
			}
		}
		if err != nil {
			return nil, err
		}
		if changed {
			if out == nil {
				out = make(agentcore.MessageList, len(msgs))
				copy(out, msgs)
			}
			out[i] = nextMsg
		}
	}
	if out == nil {
		return msgs, nil
	}
	return out, nil
}

func scaleContentList(content agentcore.ContentList, lim config.ImageInputLimits) (agentcore.ContentList, bool, error) {
	if len(content) == 0 {
		return content, false, nil
	}
	var out agentcore.ContentList
	for i, block := range content {
		img, ok := block.(agentcore.ImageContent)
		if !ok {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(img.Data)
		if err != nil {
			return nil, false, fmt.Errorf("image scale: invalid base64 image data: %w", err)
		}
		scaled, outMIME, err := config.ScaleImage(raw, img.MimeType, lim)
		if err != nil {
			return nil, false, err
		}
		if bytes.Equal(scaled, raw) && outMIME == img.MimeType {
			continue
		}
		if out == nil {
			out = make(agentcore.ContentList, len(content))
			copy(out, content)
		}
		cp := img
		cp.Data = base64.StdEncoding.EncodeToString(scaled)
		cp.MimeType = outMIME
		out[i] = cp
	}
	if out == nil {
		return content, false, nil
	}
	return out, true, nil
}
