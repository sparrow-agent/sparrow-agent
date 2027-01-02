package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/session"
)

type setModelConfig struct {
	provider    string
	providerSet bool
	apiKey      string
	apiKeySet   bool
	baseURL     string
	protocol    string
	baseURLSet  bool
}

// SetModelOption configures [Session.SetModel].
type SetModelOption func(*setModelConfig)

// WithModelProvider explicitly selects the provider name for [Session.SetModel].
func WithModelProvider(name string) SetModelOption {
	return func(c *setModelConfig) {
		c.provider = name
		c.providerSet = true
	}
}

// WithModelAPIKey overrides the API key for the target model's provider.
func WithModelAPIKey(key string) SetModelOption {
	return func(c *setModelConfig) {
		c.apiKey = key
		c.apiKeySet = true
	}
}

// WithModelBaseURL points the switched model at a custom endpoint and protocol
// ("openai" or "anthropic").
func WithModelBaseURL(baseURL, protocol string) SetModelOption {
	return func(c *setModelConfig) {
		c.baseURL = baseURL
		c.protocol = protocol
		c.baseURLSet = true
	}
}

// SetModel switches the active model (and optionally provider/credentials) while
// the session is idle. Returns ErrSessionBusy if a run is active, or
// ErrSessionClosed if closed. When bound to a session.Store, appends a
// model_change entry and advances LeafID.
func (s *Session) SetModel(model string, opts ...SetModelOption) error {
	release, err := s.acquireIdleOp()
	if err != nil {
		return err
	}
	defer release()
	s.persistMu.Lock()
	prevModel, prevAlias, prevProv := s.model, s.modelAlias, s.env.ProviderName
	prevBaseURL, prevProto, prevThinking := s.baseURL, s.protocol, s.runCfg.ThinkingLevel
	s.persistMu.Unlock()
	if err := s.setModelOp(model, opts...); err != nil {
		return err
	}
	s.persistMu.Lock()
	modelChanged := s.model != prevModel ||
		s.modelAlias != prevAlias ||
		s.env.ProviderName != prevProv ||
		s.baseURL != prevBaseURL ||
		s.protocol != prevProto
	thinkingChanged := s.runCfg.ThinkingLevel != prevThinking
	s.persistMu.Unlock()
	if modelChanged || thinkingChanged {
		s.markUserPlanOverride(modelChanged, thinkingChanged)
	}
	return nil
}

func (s *Session) setModelOp(model string, opts ...SetModelOption) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return errors.New("agent: SetModel requires a non-empty model id")
	}

	var cfg setModelConfig
	for _, o := range opts {
		o(&cfg)
	}

	effectiveBaseURL := s.defaultBaseURL
	effectiveProtocol := s.defaultProtocol
	if cfg.baseURLSet {
		effectiveBaseURL = cfg.baseURL
		effectiveProtocol = cfg.protocol
	}
	effectiveAPIKey := s.apiKey
	if cfg.apiKeySet {
		effectiveAPIKey = cfg.apiKey
	}

	var routingHint *config.ModelEntry
	if !cfg.baseURLSet {
		lookupProv := ""
		if cfg.providerSet {
			lookupProv = cfg.provider
		}
		routingHint = resolveRoutingEntry(s.explicitModelEntry, s.appCfg, s.catalog, lookupProv, model)
	}
	resolveProv := cfg.provider
	resolveProvSet := cfg.providerSet
	if routingHint != nil {
		entryProv, entryBaseURL, entryProtocol := cli.EffectiveEntryRouting(*routingHint, s.defaultBaseURL, s.defaultProtocol, os.Getenv)
		if !resolveProvSet {
			resolveProv = entryProv
			resolveProvSet = entryProv != ""
		}
		if !cfg.baseURLSet {
			effectiveBaseURL = entryBaseURL
			effectiveProtocol = entryProtocol
		}
	}

	var (
		nextProv     provider.Provider
		nextProvName string
		pErr         error
	)
	switch {
	case (cfg.baseURLSet || (routingHint != nil && strings.TrimSpace(routingHint.BaseURL) != "")) && effectiveBaseURL != "":
		nextProv, nextProvName, pErr = provider.ResolveProvider(model, effectiveBaseURL, effectiveProtocol, resolveProv, os.Getenv)
	case resolveProvSet && resolveProv != "":
		if _, ok := provider.LookupProviderSpec(resolveProv); ok {
			nextProv, nextProvName, pErr = provider.ResolveNamedProvider(resolveProv, model, effectiveBaseURL, effectiveProtocol, os.Getenv)
		} else {
			nextProv, nextProvName, pErr = provider.ResolveProvider(model, effectiveBaseURL, effectiveProtocol, resolveProv, os.Getenv)
		}
	case effectiveBaseURL != "" || effectiveProtocol != "":
		nextProv, nextProvName, pErr = provider.ResolveProvider(model, effectiveBaseURL, effectiveProtocol, "", os.Getenv)
	default:
		nextProv, nextProvName, pErr = provider.ResolveProvider(model, "", "", "", os.Getenv)
	}
	if pErr != nil {
		return pErr
	}

	resolvedModel := provider.ResolvedModelID(nextProv, nextProvName, model)
	nextAlias := modelAliasFor(model, resolvedModel)
	nextEntry := resolveActiveModelEntryWithAlias(s.explicitModelEntry, s.appCfg, s.catalog, nextProvName, resolvedModel, nextAlias)
	if nextEntry == nil && routingHint != nil {
		nextEntry = cloneModelEntry(*routingHint)
	}

	prevThinking := s.runCfg.ThinkingLevel
	nextThinking := prevThinking
	if s.catalog != nil || nextEntry != nil {
		switch {
		case s.thinkingOverride != "":
			nextThinking = s.thinkingOverride
		case nextEntry != nil && strings.TrimSpace(nextEntry.ThinkingLevel) != "":
			tl, tErr := run.ResolveThinkingLevel(strings.TrimSpace(nextEntry.ThinkingLevel))
			if tErr != nil {
				return tErr
			}
			nextThinking = tl
		case s.defaultThinking != "":
			nextThinking = s.defaultThinking
		}
	}
	resolved := resolveEffectiveModelSettings(nextEntry, s.appCfg, nextProvName, resolvedModel, nextThinking, s.contextWindow, s.contextWindowSet)

	// Idempotent no-op when model, alias, provider, endpoint, API key, and thinking are unchanged.
	explicit := strings.TrimSpace(resolveProv) != ""
	if explicit == s.providerExplicit && resolvedModel == s.model && nextAlias == s.modelAlias && nextProvName == s.env.ProviderName && nextThinking == prevThinking &&
		effectiveBaseURL == s.baseURL && effectiveProtocol == s.protocol && !cfg.apiKeySet && !cfg.baseURLSet {
		return nil
	}

	s.persistMu.Lock()
	if s.store != nil {
		now := time.Now().UTC()
		parent := s.leafID
		var toAppend []session.Entry
		if resolvedModel != s.model || nextAlias != s.modelAlias || nextProvName != s.env.ProviderName || cfg.baseURLSet {
			mcID := session.NewEntryID()
			toAppend = append(toAppend, session.Entry{
				ID:        mcID,
				ParentID:  parent,
				Timestamp: now,
				Type:      session.EntryTypeModelChange,
				ModelChange: &session.ModelChangeData{
					Provider:   nextProvName,
					Model:      resolvedModel,
					ModelAlias: nextAlias,
				},
			})
			parent = mcID
		}
		if nextThinking != prevThinking {
			tcID := session.NewEntryID()
			toAppend = append(toAppend, session.Entry{
				ID:        tcID,
				ParentID:  parent,
				Timestamp: now,
				Type:      session.EntryTypeThinkingLevelChange,
				ThinkingLevelChange: &session.ThinkingLevelChangeData{
					Level: string(nextThinking),
				},
			})
		}
		if len(toAppend) > 0 {
			if seed, ok := s.rootToolSetEntryLocked(now); ok {
				toAppend[0].ParentID = seed.ID
				toAppend = append([]session.Entry{seed}, toAppend...)
			}
			appended, aErr := s.store.Append(s.id, toAppend...)
			if aErr != nil {
				s.persistMu.Unlock()
				return aErr
			}
			s.pendingRootTools = false
			s.leafID = appended[len(appended)-1].ID
		}
	}

	s.baseURL = effectiveBaseURL
	s.protocol = effectiveProtocol
	s.providerExplicit = explicit
	if cfg.apiKeySet && s.creds != nil {
		// Store per-provider credential override without overwriting s.apiKey
		// (which belongs to s.baseProvName) so switching back to another
		// provider via SwitchLeaf/Reset never leaks this key cross-provider.
		s.creds.SetOverride(nextProvName, effectiveAPIKey)
		if nextProvName == s.baseProvName {
			s.apiKey = effectiveAPIKey
		}
	}
	s.env.Provider = nextProv
	s.env.ProviderName = nextProvName
	s.model = resolvedModel
	s.modelAlias = nextAlias
	s.activeModelEntry = nextEntry
	s.activeImageLimits = resolved.imageLimits
	s.runCfg.Provider = nextProvName
	s.runCfg.Model = resolvedModel
	s.runCfg.ThinkingLevel = nextThinking
	s.runCfg.Stream = provider.StreamFnFromProvider(nextProv)
	s.runCfg.ContextWindow = resolved.contextWindow
	s.runCfg.Compaction = resolved.compaction
	s.runCfg.Temperature = resolved.temperature
	s.runCfg.TopP = resolved.topP
	s.env.SetSubagentRuntime(s.model, s.env.ProviderName, s.env.Provider, s.creds, s.runCfg.ContextWindow, s.runCfg.Compaction, run.SubagentRoute{BaseURL: s.baseURL, Protocol: s.protocol, ProviderExplicit: s.providerExplicit})
	s.env.SetSubagentThinkingLevel(s.runCfg.ThinkingLevel)
	syncSubagentModelParams(&s.env, s.runCfg.Temperature, s.runCfg.TopP, s.activeImageLimits, s.activeModelEntry)
	s.persistMu.Unlock()
	return nil
}

// SetThinkingLevel updates the active reasoning effort ("off"|"minimal"|"low"|
// "medium"|"high"|"xhigh"|"max") while idle. Returns ErrSessionBusy if running
// or ErrSessionClosed if closed. When bound to a session.Store, appends a
// thinking_level_change entry and advances LeafID.
func (s *Session) SetThinkingLevel(level string) error {
	release, err := s.acquireIdleOp()
	if err != nil {
		return err
	}
	defer release()
	s.persistMu.Lock()
	prevThinking := s.runCfg.ThinkingLevel
	s.persistMu.Unlock()
	if err := s.setThinkingLevelOp(level); err != nil {
		return err
	}
	s.persistMu.Lock()
	changed := s.runCfg.ThinkingLevel != prevThinking
	s.persistMu.Unlock()
	if changed {
		s.markUserPlanOverride(false, true)
	}
	return nil
}

func (s *Session) setThinkingLevelOp(level string) error {
	resolved, err := run.ResolveThinkingLevel(level)
	if err != nil {
		return err
	}

	s.persistMu.Lock()
	if resolved == s.runCfg.ThinkingLevel {
		s.defaultThinking = resolved
		s.thinkingOverride = ""
		s.persistMu.Unlock()
		return nil
	}
	if s.store != nil {
		now := time.Now().UTC()
		entry := session.Entry{
			ID:        session.NewEntryID(),
			ParentID:  s.leafID,
			Timestamp: now,
			Type:      session.EntryTypeThinkingLevelChange,
			ThinkingLevelChange: &session.ThinkingLevelChangeData{
				Level: string(resolved),
			},
		}
		toAppend := []session.Entry{entry}
		if seed, ok := s.rootToolSetEntryLocked(now); ok {
			entry.ParentID = seed.ID
			toAppend = []session.Entry{seed, entry}
		}
		appended, aErr := s.store.Append(s.id, toAppend...)
		if aErr != nil {
			s.persistMu.Unlock()
			return aErr
		}
		s.pendingRootTools = false
		s.leafID = appended[len(appended)-1].ID
	}
	s.defaultThinking = resolved
	s.thinkingOverride = ""
	s.runCfg.ThinkingLevel = resolved
	s.env.SetSubagentThinkingLevel(resolved)
	if s.activeModelEntry != nil {
		s.runCfg.Temperature, s.runCfg.TopP = cli.ResolveEntrySamplingParams(s.activeModelEntry, resolved)
	}
	syncSubagentModelParams(&s.env, s.runCfg.Temperature, s.runCfg.TopP, s.activeImageLimits, s.activeModelEntry)
	s.persistMu.Unlock()
	return nil
}

// ThinkingLevel returns the session's active reasoning-effort level string.
func (s *Session) ThinkingLevel() string {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	return string(s.runCfg.ThinkingLevel)
}

// SetTools adjusts the active tool set dynamically using *, name, +name, -name
// rules while the session is idle. Updates both the model-advertised tool list
// and sub-agent inheritance. Returns ErrSessionBusy if running or
// ErrSessionClosed if closed. When bound to a session.Store, appends a
// "sparrow.tool_set" custom entry and advances LeafID.
func (s *Session) SetTools(rules ...string) error {
	release, err := s.acquireIdleOp()
	if err != nil {
		return err
	}
	defer release()

	nextTools, err := run.EvaluateToolRules(s.allTools, s.env.Tools, rules)
	if err != nil {
		return err
	}

	names := make([]string, len(nextTools))
	for i, t := range nextTools {
		names[i] = t.Name()
	}

	s.persistMu.Lock()
	if s.store != nil {
		payload, mErr := json.Marshal(struct {
			Tools []string `json:"tools"`
		}{Tools: names})
		if mErr != nil {
			s.persistMu.Unlock()
			return mErr
		}
		entry := session.Entry{
			ID:        session.NewEntryID(),
			ParentID:  s.leafID,
			Timestamp: time.Now().UTC(),
			Type:      session.EntryTypeCustom,
			Custom: &session.CustomData{
				CustomType: session.ToolSetCustomType,
				Data:       payload,
			},
		}
		appended, aErr := s.store.Append(s.id, entry)
		if aErr != nil {
			s.persistMu.Unlock()
			return aErr
		}
		s.pendingRootTools = false
		s.leafID = appended[len(appended)-1].ID
	}
	s.applyActiveToolsLocked(nextTools)
	s.persistMu.Unlock()
	return nil
}

func (s *Session) applyActiveToolsLocked(tools []agentcore.AgentTool) {
	tools = run.SyncBashBackgroundMode(tools)
	s.env.Tools = tools
	s.agentCtx.Tools = tools
	s.runCfg.Batch.Registry = run.ToolRegistry(tools)
	s.env.SetSubagentTools(tools)
}

func (s *Session) restoreToolsWithCustomLocked(names []string, customNames map[string]bool) {
	if len(s.allTools) == 0 {
		s.applyActiveToolsLocked(nil)
		return
	}
	want := make(map[string]bool, len(names)+len(customNames))
	for _, n := range names {
		want[strings.ToLower(strings.TrimSpace(n))] = true
	}
	for n := range customNames {
		want[n] = true
	}
	if len(want) == 0 {
		s.applyActiveToolsLocked([]agentcore.AgentTool{})
		return
	}
	selected := make([]agentcore.AgentTool, 0, len(want))
	for _, t := range s.allTools {
		if want[strings.ToLower(t.Name())] {
			selected = append(selected, t)
		}
	}
	s.applyActiveToolsLocked(selected)
}

type compactConfig struct {
	instructions string
}

// CompactOption configures [Session.Compact].
type CompactOption func(*compactConfig)

// WithCompactInstructions provides custom focus guidance for manual compaction.
func WithCompactInstructions(instructions string) CompactOption {
	return func(c *compactConfig) { c.instructions = instructions }
}

// CompactionResult summarizes the outcome of a manual [Session.Compact] call.
type CompactionResult struct {
	Summary         string `json:"summary"`
	TokensBefore    int    `json:"tokensBefore"`
	TokensAfter     int    `json:"tokensAfter"`
	SummarizedCount int    `json:"summarizedCount"`
	KeptCount       int    `json:"keptCount"`
	Usage           Usage  `json:"usage,omitempty"`
}

// Compact manually triggers context compaction on the active branch while idle.
// Returns ErrSessionBusy if running or ErrSessionClosed if closed. Invokes
// Hooks.BeforeCompact, emits EventCompactionStart/End and
// EventUsage(source="compaction"), and appends EntryTypeCompaction +
// EntryTypeUsage when bound to a Store.
func (s *Session) Compact(ctx context.Context, opts ...CompactOption) (*CompactionResult, error) {
	release, err := s.acquireIdleOp()
	if err != nil {
		return nil, err
	}
	defer release()

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var cfg compactConfig
	for _, o := range opts {
		o(&cfg)
	}

	before := compaction.EstimateContextTokens(s.agentCtx.Messages).Tokens
	effectiveInstr := cfg.instructions
	if cancel, cancelReason, override := s.runBeforeCompactHooks(ctx, "manual", before, effectiveInstr); cancel {
		if cancelReason == "" {
			cancelReason = "compaction canceled by BeforeCompact hook"
		}
		s.emitEvent(CompactionEndEvent{
			Reason:       "manual",
			TokensBefore: before,
			TokensAfter:  before,
			KeptCount:    len(s.agentCtx.Messages),
			ErrorMessage: cancelReason,
		})
		return nil, errors.New(cancelReason)
	} else if override != nil {
		effectiveInstr = *override
	}

	s.emitEvent(CompactionStartEvent{
		Reason:       "manual",
		TokensBefore: before,
	})

	sumModel := provider.Model{
		Provider:      s.env.ProviderName,
		ID:            s.model,
		ContextWindow: s.runCfg.ContextWindow,
	}
	key, oauth := provider.StreamKey(ctx, s.env.ProviderName, s.runCfg.APIKey, s.runCfg.GetAPIKey)
	settings := s.runCfg.Compaction
	if settings.ReserveTokens <= 0 {
		settings.ReserveTokens = compaction.DefaultCompactionSettings.ReserveTokens
	}
	if settings.KeepRecentTokens <= 0 {
		settings.KeepRecentTokens = compaction.DefaultCompactionSettings.KeepRecentTokens
	}
	scfg := provider.StreamConfig{APIKey: key, OAuth: oauth, ThinkingLevel: s.runCfg.ThinkingLevel}
	prevIdx, prevDetails, prevSummary := compaction.FindPreviousCompaction(s.agentCtx.Messages)

	res, err := compaction.CompactWithInstructions(
		ctx, cli.WithOutputSettings(s.runCfg.Stream, s.activeModelEntry), sumModel, s.agentCtx.Messages, settings,
		prevIdx, prevDetails, prevSummary, effectiveInstr, scfg,
	)
	if err != nil {
		s.emitEvent(CompactionEndEvent{
			Reason:       "manual",
			TokensBefore: before,
			TokensAfter:  before,
			KeptCount:    len(s.agentCtx.Messages),
			ErrorMessage: err.Error(),
		})
		return nil, err
	}
	if res == nil {
		s.emitEvent(CompactionEndEvent{
			Reason:       "manual",
			TokensBefore: before,
			TokensAfter:  before,
			KeptCount:    len(s.agentCtx.Messages),
		})
		return &CompactionResult{
			TokensBefore: before,
			TokensAfter:  before,
			KeptCount:    len(s.agentCtx.Messages),
		}, nil
	}

	now := time.Now().UnixMilli()
	s.persistMu.Lock()
	s.persistErr = nil
	s.persistMu.Unlock()
	s.handleCompacted(s.agentCtx.Messages, res, now)
	s.persistMu.Lock()
	pErr := s.persistErr
	s.persistMu.Unlock()
	if pErr != nil {
		s.emitEvent(CompactionEndEvent{
			Reason:       "manual",
			TokensBefore: before,
			TokensAfter:  before,
			KeptCount:    len(s.agentCtx.Messages),
			ErrorMessage: pErr.Error(),
		})
		return nil, pErr
	}

	rebuilt := res.RebuildContext(s.agentCtx.Messages, now)
	summarized := len(s.agentCtx.Messages) - (len(rebuilt) - 1)
	s.agentCtx.Messages = rebuilt
	after := compaction.EstimateContextTokens(rebuilt).Tokens

	var pubUsage Usage
	if res.Usage != nil {
		pubUsage = Usage{
			InputTokens:         res.Usage.InputTokens,
			OutputTokens:        res.Usage.OutputTokens,
			CacheReadTokens:     res.Usage.CacheReadTokens,
			CacheWriteTokens:    res.Usage.CacheWriteTokens,
			EstimatedCostUSD:    res.Usage.EstimatedCostUSD,
			ContextUsedTokens:   after,
			ContextWindowTokens: s.runCfg.ContextWindow,
		}
		if uErr := s.appendUsage(UsageRecord{
			Source:           "compaction",
			Provider:         s.env.ProviderName,
			Model:            s.model,
			InputTokens:      res.Usage.InputTokens,
			OutputTokens:     res.Usage.OutputTokens,
			CacheReadTokens:  res.Usage.CacheReadTokens,
			CacheWriteTokens: res.Usage.CacheWriteTokens,
			EstimatedCostUSD: res.Usage.EstimatedCostUSD,
		}, true); uErr != nil {
			s.emitEvent(CompactionEndEvent{Reason: "manual", TokensBefore: before, TokensAfter: after, SummarizedCount: summarized, KeptCount: len(rebuilt) - 1, ErrorMessage: uErr.Error()})
			return nil, uErr
		}
	}

	s.emitEvent(CompactionEndEvent{
		Reason:          "manual",
		TokensBefore:    before,
		TokensAfter:     after,
		SummarizedCount: summarized,
		KeptCount:       len(rebuilt) - 1,
	})

	return &CompactionResult{
		Summary:         res.Summary,
		TokensBefore:    before,
		TokensAfter:     after,
		SummarizedCount: summarized,
		KeptCount:       len(rebuilt) - 1,
		Usage:           pubUsage,
	}, nil
}

// UsageRecord records non-message token/cost usage (such as sub-agent runs,
// hooks, compactions, or extensions).
type UsageRecord struct {
	Source           string         `json:"source"`
	Provider         string         `json:"provider,omitempty"`
	Model            string         `json:"model,omitempty"`
	InputTokens      int            `json:"inputTokens,omitempty"`
	OutputTokens     int            `json:"outputTokens,omitempty"`
	CacheReadTokens  int            `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int            `json:"cacheWriteTokens,omitempty"`
	EstimatedCostUSD float64        `json:"estimatedCostUsd,omitempty"`
	Metadata         map[string]any `json:"metadata,omitempty"`
}

// AppendUsage records non-message token/cost usage onto the active branch and
// notifies EventUsage subscribers. Safe to call concurrently, including while a
// run is active.
func (s *Session) AppendUsage(rec UsageRecord) error {
	return s.appendUsage(rec, false)
}

func (s *Session) appendUsage(rec UsageRecord, allowClosing bool) error {
	s.stateMu.Lock()
	if s.state == stateClosed || (!allowClosing && s.closing) {
		s.stateMu.Unlock()
		return ErrSessionClosed
	}
	if !allowClosing {
		s.idleOps.Add(1)
		defer s.idleOps.Done()
	}
	s.stateMu.Unlock()

	if strings.TrimSpace(rec.Source) == "" {
		return fmt.Errorf("agent: AppendUsage requires a non-empty source")
	}

	s.persistMu.Lock()
	if rec.Provider == "" {
		rec.Provider = s.env.ProviderName
	}
	if rec.Model == "" {
		rec.Model = s.model
	}
	ctxWindow := s.runCfg.ContextWindow
	if s.store != nil {
		var rawMeta json.RawMessage
		if len(rec.Metadata) > 0 {
			b, mErr := json.Marshal(rec.Metadata)
			if mErr != nil {
				s.persistMu.Unlock()
				return fmt.Errorf("agent: AppendUsage marshal metadata: %w", mErr)
			}
			rawMeta = b
		}
		now := time.Now().UTC()
		entry := session.Entry{
			ID:        session.NewEntryID(),
			ParentID:  s.leafID,
			Timestamp: now,
			Type:      session.EntryTypeUsage,
			Usage: &session.UsageEntryData{
				Source:           rec.Source,
				Provider:         rec.Provider,
				Model:            rec.Model,
				InputTokens:      rec.InputTokens,
				OutputTokens:     rec.OutputTokens,
				CacheReadTokens:  rec.CacheReadTokens,
				CacheWriteTokens: rec.CacheWriteTokens,
				EstimatedCostUSD: rec.EstimatedCostUSD,
				Metadata:         rawMeta,
			},
		}
		toAppend := []session.Entry{entry}
		if seed, ok := s.rootToolSetEntryLocked(now); ok {
			entry.ParentID = seed.ID
			toAppend = []session.Entry{seed, entry}
		}
		appended, err := s.store.Append(s.id, toAppend...)
		if err != nil {
			s.persistMu.Unlock()
			return err
		}
		s.pendingRootTools = false
		s.leafID = appended[len(appended)-1].ID
	}
	s.persistMu.Unlock()

	s.emitEvent(UsageEvent{
		Source:   rec.Source,
		Provider: rec.Provider,
		Model:    rec.Model,
		Usage: Usage{
			InputTokens:         rec.InputTokens,
			OutputTokens:        rec.OutputTokens,
			CacheReadTokens:     rec.CacheReadTokens,
			CacheWriteTokens:    rec.CacheWriteTokens,
			EstimatedCostUSD:    rec.EstimatedCostUSD,
			ContextWindowTokens: ctxWindow,
		},
	})
	return nil
}

func (s *Session) acquireIdleOp() (func(), error) {
	s.stateMu.Lock()
	switch {
	case s.state == stateClosed || s.closing:
		s.stateMu.Unlock()
		return nil, ErrSessionClosed
	case s.state != stateIdle || s.opBusy:
		s.stateMu.Unlock()
		return nil, ErrSessionBusy
	}
	s.opBusy = true
	s.idleOps.Add(1)
	s.stateMu.Unlock()
	return func() {
		s.stateMu.Lock()
		s.opBusy = false
		s.idleOps.Done()
		s.stateMu.Unlock()
	}, nil
}

// sanitizeCrossModelThinking strips ThinkingContent blocks from outbound
// AssistantMessages that originated from a different (provider, model) pair
// than the active model, without mutating agentCtx.Messages or on-disk JSONL
// (pi v1.3 Clean Model Switching).
func sanitizeCrossModelThinking(msgs agentcore.MessageList, activeProvider, activeModel string) agentcore.MessageList {
	if len(msgs) == 0 || activeModel == "" {
		return msgs
	}
	var out agentcore.MessageList
	for i, m := range msgs {
		am, ok := m.(agentcore.AssistantMessage)
		if !ok {
			if out != nil {
				out = append(out, m)
			}
			continue
		}
		// Compare against Model (falling back to ResponseModel for providers or
		// legacy histories that only populated ResponseModel). Only strip when
		// the message came from a different model or provider.
		msgModel := am.Model
		if msgModel == "" {
			msgModel = am.ResponseModel
		}
		sameModel := msgModel == activeModel && (am.Provider == "" || activeProvider == "" || am.Provider == activeProvider)
		if sameModel {
			if out != nil {
				out = append(out, m)
			}
			continue
		}
		hasThinking := false
		for _, b := range am.Content {
			if _, isThink := b.(agentcore.ThinkingContent); isThink {
				hasThinking = true
				break
			}
		}
		if !hasThinking {
			if out != nil {
				out = append(out, m)
			}
			continue
		}
		if out == nil {
			out = make(agentcore.MessageList, i, len(msgs))
			copy(out, msgs[:i])
		}
		filtered := make(agentcore.ContentList, 0, len(am.Content))
		for _, b := range am.Content {
			if _, isThink := b.(agentcore.ThinkingContent); !isThink {
				filtered = append(filtered, b)
			}
		}
		if len(filtered) == 0 {
			filtered = agentcore.ContentList{agentcore.NewTextContent(" ")}
		}
		am.Content = filtered
		out = append(out, am)
	}
	if out == nil {
		return msgs
	}
	return out
}
