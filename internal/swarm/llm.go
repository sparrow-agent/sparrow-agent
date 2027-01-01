// Package swarm provides per-invocation LLM resolution for sub-agents and (in
// later layers) multi-agent worker orchestration. It depends only on config,
// provider and agentcore so both `run` and `cli` can compose it without cycles.
package swarm

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// ParentLLM captures the live parent model binding that sub-agent calls inherit
// when they omit model/connection/provider overrides.
type ParentLLM struct {
	Model            string
	ProviderName     string
	ProviderExplicit bool // Selected by configuration, not inferred from the parent model.
	Provider         provider.Provider
	BaseURL          string
	Protocol         string
	ThinkingLevel    agentcore.ThinkingLevel
	ContextWindow    int
	FetchedModels    []string
	Stream           provider.StreamFn
	GetAPIKey        func(ctx context.Context, providerName string) string
}

// ModelRequest describes the optional LLM selection fields on one task/worker
// call. Empty fields inherit from the parent.
type ModelRequest struct {
	Model         string
	Provider      string
	Connection    string
	ThinkingLevel string
}

// ResolvedLLM is a resolved, runnable model binding. Credentials are captured
// per resolution so concurrent calls on different connections never share a
// mutable active override.
type ResolvedLLM struct {
	Model           string
	ProviderName    string
	Connection      string
	BaseURL         string
	Protocol        string
	ThinkingLevel   agentcore.ThinkingLevel
	ContextWindow   int
	MaxOutputTokens int
	ServiceTier     string
	Entry           *pubconfig.ModelEntry
	Stream          provider.StreamFn
	GetAPIKey       func(ctx context.Context, providerName string) string
	Source          string
}

// Display returns a concise model[@effort] label for status rows and boards.
func (r ResolvedLLM) Display() string {
	if r.Model == "" {
		return "(unset)"
	}
	if r.ThinkingLevel != "" && r.ThinkingLevel != agentcore.ThinkingOff {
		return fmt.Sprintf("%s@%s", r.Model, r.ThinkingLevel)
	}
	return r.Model
}

// LLMResolver resolves task and worker model selections against live parent
// settings, [swarm.models] aliases, named [connections] and built-in providers.
type LLMResolver struct {
	mu             sync.RWMutex
	parentFn       func() ParentLLM
	fileCfg        pubconfig.Config
	env            func(string) string
	streamOverride func(ResolvedLLM) provider.StreamFn
}

func NewLLMResolver(parentFn func() ParentLLM, fileCfg pubconfig.Config, env func(string) string) *LLMResolver {
	if env == nil {
		env = os.Getenv
	}
	return &LLMResolver{parentFn: parentFn, fileCfg: fileCfg, env: env}
}

// BindParent replaces the live parent-settings callback (safe for concurrent
// use with Resolve).
func (r *LLMResolver) BindParent(fn func() ParentLLM) {
	r.mu.Lock()
	r.parentFn = fn
	r.mu.Unlock()
}

func (r *LLMResolver) fileConfigSnapshot() pubconfig.Config {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.fileCfg
}

// SetStreamOverrideForTest replaces outbound provider streams in offline unit
// tests and relaxes external provider/credential preflight checks.
func (r *LLMResolver) SetStreamOverrideForTest(fn func(ResolvedLLM) provider.StreamFn) {
	r.mu.Lock()
	r.streamOverride = fn
	r.mu.Unlock()
}

func (r *LLMResolver) parent() ParentLLM {
	r.mu.RLock()
	fn := r.parentFn
	r.mu.RUnlock()
	if fn == nil {
		return ParentLLM{}
	}
	return fn()
}

func (r *LLMResolver) override() func(ResolvedLLM) provider.StreamFn {
	r.mu.RLock()
	fn := r.streamOverride
	r.mu.RUnlock()
	return fn
}

func (r *LLMResolver) Resolve(req ModelRequest) (ResolvedLLM, error) {
	parent := r.parent()
	override := r.override()
	fileCfg := r.fileConfigSnapshot()

	rawModel := strings.TrimSpace(req.Model)
	rawProvider := strings.TrimSpace(req.Provider)
	rawConn := strings.TrimSpace(req.Connection)
	rawThink := strings.TrimSpace(req.ThinkingLevel)

	var parsedThink agentcore.ThinkingLevel
	if rawModel != "" {
		m, th, err := splitModelEffort(rawModel)
		if err != nil {
			return ResolvedLLM{}, err
		}
		rawModel = m
		parsedThink = th
	}
	if rawThink != "" {
		th, err := parseThinkingLevel(rawThink)
		if err != nil {
			return ResolvedLLM{}, err
		}
		parsedThink = th
	}

	// Expand [swarm.models] aliases when connection/provider not forced.
	source := ""
	if rawModel != "" && rawConn == "" && rawProvider == "" {
		seen := map[string]bool{}
		for depth := 0; depth < 4; depth++ {
			target, ok := lookupFold(fileCfg.Swarm.Models, rawModel)
			if !ok {
				break
			}
			key := strings.ToLower(rawModel)
			if seen[key] {
				return ResolvedLLM{}, fmt.Errorf("swarm model alias cycle involving %q", rawModel)
			}
			seen[key] = true
			if source == "" {
				source = "alias:" + rawModel
			}
			nextModel, nextThink, err := splitModelEffort(strings.TrimSpace(target))
			if err != nil {
				return ResolvedLLM{}, fmt.Errorf("swarm model alias %q: %w", rawModel, err)
			}
			rawModel = nextModel
			if parsedThink == "" && nextThink != "" {
				parsedThink = nextThink
			}
		}
		if _, ok := lookupFold(fileCfg.Swarm.Models, rawModel); ok {
			return ResolvedLLM{}, fmt.Errorf("swarm model alias nesting exceeds 4 levels at %q", rawModel)
		}
	}

	// Inherit parent live configuration.
	if (rawModel == "" || strings.EqualFold(rawModel, "inherit") || strings.EqualFold(rawModel, "auto")) &&
		rawConn == "" && rawProvider == "" {
		stream := parent.Stream
		if stream == nil && parent.Provider != nil {
			stream = provider.StreamFnFromProvider(parent.Provider)
		}
		res := ResolvedLLM{
			Model:         parent.Model,
			ProviderName:  parent.ProviderName,
			BaseURL:       parent.BaseURL,
			Protocol:      parent.Protocol,
			ThinkingLevel: parent.ThinkingLevel,
			ContextWindow: parent.ContextWindow,
			Stream:        stream,
			GetAPIKey:     parent.GetAPIKey,
			Source:        "inherit",
		}
		if parsedThink != "" {
			res.ThinkingLevel = parsedThink
		}
		if override != nil {
			res.Stream = override(res)
		}
		return res, nil
	}

	// "<connection>:<model>" shorthand when prefix names a configured connection.
	if rawModel != "" {
		if idx := strings.IndexByte(rawModel, ':'); idx > 0 {
			prefix := strings.TrimSpace(rawModel[:idx])
			suffix := strings.TrimSpace(rawModel[idx+1:])
			if _, canonical, ok := lookupConnection(fileCfg.Connections, prefix); ok && suffix != "" {
				if rawConn != "" && !strings.EqualFold(rawConn, canonical) {
					return ResolvedLLM{}, fmt.Errorf("conflicting connection selectors %q and %q", rawConn, canonical)
				}
				rawConn = canonical
				rawModel = suffix
			}
		}
	}

	// Connection named by model or provider field.
	if rawConn == "" {
		if _, canonical, ok := lookupConnection(fileCfg.Connections, rawModel); ok {
			rawConn, rawModel = canonical, ""
		} else if rawProvider != "" {
			if _, canonical, ok := lookupConnection(fileCfg.Connections, rawProvider); ok {
				rawConn, rawProvider = canonical, ""
			}
		}
	}

	if rawConn != "" {
		return r.resolveConnection(fileCfg, rawConn, rawModel, parsedThink, source, override)
	}
	return r.resolveGeneral(fileCfg, rawModel, rawProvider, parsedThink, source, override, parent)
}

func (r *LLMResolver) resolveConnection(fileCfg pubconfig.Config, connName, modelOverride string, think agentcore.ThinkingLevel, aliasSource string, override func(ResolvedLLM) provider.StreamFn) (ResolvedLLM, error) {
	conn, canonicalName, ok := lookupConnection(fileCfg.Connections, connName)
	if !ok {
		return ResolvedLLM{}, fmt.Errorf("unknown connection %q", connName)
	}
	connName = canonicalName
	modelID := strings.TrimSpace(modelOverride)
	if modelID == "" {
		modelID = strings.TrimSpace(conn.Model)
	}
	providerName := strings.TrimSpace(conn.Provider)
	baseURL := strings.TrimSpace(conn.BaseURL)
	protocol := strings.TrimSpace(conn.Protocol)
	if providerName == "" && protocol == "" {
		protocol = provider.ProtocolOpenAI
	}
	if modelID == "" {
		if providerName != "" {
			modelID = provider.CanonicalizeModel(providerName)
		} else {
			return ResolvedLLM{}, fmt.Errorf("connection %q has no default model; specify %s:<model>", connName, connName)
		}
	}

	// Reuse B2's model projection so [[models]] settings (including output
	// params and context window) merge onto the connection consistently.
	entry := pubconfig.ModelEntry{ID: modelID}
	projected, projErr := fileCfg.ConnectionModels(modelID)
	if projErr != nil {
		return ResolvedLLM{}, projErr
	}
	wantShort := modelID
	if idx := strings.IndexByte(wantShort, ':'); idx > 0 {
		if _, _, ok := lookupConnection(fileCfg.Connections, wantShort[:idx]); ok {
			wantShort = strings.TrimSpace(wantShort[idx+1:])
		}
	}
	for _, e := range projected {
		if e.Connection == connName && (e.WireID == wantShort || strings.TrimPrefix(e.ID, connName+":") == wantShort || e.ID == modelID) {
			entry = e
			break
		}
	}
	wireSpec := strings.TrimSpace(entry.RequestModel())
	if wireSpec == "" {
		wireSpec = wantShort
	}
	if eProvider := strings.TrimSpace(entry.Provider); eProvider != "" {
		providerName = eProvider
	}
	if entry.BaseURL != "" {
		baseURL = entry.BaseURL
	}
	if entry.Protocol != "" {
		protocol = entry.Protocol
	}
	if err := entry.ValidateOutput(); err != nil {
		return ResolvedLLM{}, fmt.Errorf("connection %q: %w", connName, err)
	}
	if think == "" && entry.ThinkingLevel != "" {
		th, err := parseThinkingLevel(entry.ThinkingLevel)
		if err != nil {
			return ResolvedLLM{}, fmt.Errorf("connection %q thinking_level: %w", connName, err)
		}
		think = th
	}
	if think == "" {
		think = r.parent().ThinkingLevel
	}
	if think == "" {
		think = agentcore.ThinkingMedium
	}
	cw, _ := entry.ContextWindow.ResolveContextWindow()
	if cw <= 0 {
		cw = provider.LookupPresetContextWindow(providerName, wireSpec)
	}
	if cw <= 0 {
		cw = 128000
	}

	prov, resolvedName, err := provider.ResolveProvider(wireSpec, baseURL, protocol, providerName, r.env)
	if err != nil {
		if override == nil {
			return ResolvedLLM{}, fmt.Errorf("connection %q: %w", connName, err)
		}
		resolvedName = firstNonEmptyTrimmed(providerName, connName, "test")
	}
	modelID = provider.ResolvedModelID(prov, resolvedName, provider.CanonicalizeModel(wireSpec))

	// Resolve the connection's own credential reference (never parent keys).
	credRef := strings.TrimSpace(entry.Credential)
	for _, rawM := range fileCfg.Models {
		if rawM.Connection == connName && rawM.ID == wantShort && strings.TrimSpace(rawM.Credential) != "" {
			credRef = strings.TrimSpace(rawM.Credential)
			break
		}
	}
	var keyFn func(context.Context, string) string
	if credRef != "" {
		key, kerr := provider.ResolveCredentialReference(provider.CredentialFilePath(), credRef)
		if kerr != nil && override == nil {
			return ResolvedLLM{}, fmt.Errorf("connection %q: credential %q: %w", connName, credRef, kerr)
		}
		keyCopy := key
		keyFn = func(context.Context, string) string { return keyCopy }
	} else if baseURL == "" {
		envKey := r.envAPIKey(resolvedName)
		keyFn = func(context.Context, string) string { return envKey }
		if envKey == "" && requiresAPIKey(resolvedName) && override == nil {
			return ResolvedLLM{}, missingKeyError(connName, resolvedName, modelID)
		}
	} else {
		// Custom gateway without a named credential: never borrow parent keys.
		keyFn = func(context.Context, string) string { return "" }
		if requiresAPIKey(resolvedName) && override == nil {
			return ResolvedLLM{}, fmt.Errorf("connection %q (model %s): missing API key; set its credential reference in [connections.%s]", connName, modelID, connName)
		}
	}

	res := ResolvedLLM{
		Model:           modelID,
		ProviderName:    resolvedName,
		Connection:      connName,
		BaseURL:         baseURL,
		Protocol:        protocol,
		ThinkingLevel:   think,
		ContextWindow:   cw,
		MaxOutputTokens: entry.MaxOutputTokens,
		ServiceTier:     entry.ServiceTier,
		Entry:           cloneEntryPtr(&entry),
		Source:          firstNonEmptyTrimmed(aliasSource, "connection:"+connName),
		GetAPIKey:       keyFn,
	}
	if override != nil {
		res.Stream = override(res)
	} else {
		res.Stream = res.outputStream(provider.StreamFnFromProvider(prov))
	}
	return res, nil
}

func (r *LLMResolver) resolveGeneral(fileCfg pubconfig.Config, rawModel, rawProvider string, think agentcore.ThinkingLevel, source string, override func(ResolvedLLM) provider.StreamFn, parent ParentLLM) (ResolvedLLM, error) {
	// Configured unconnected [[models]] entry match first.
	var entry *pubconfig.ModelEntry
	if rawModel != "" {
		for i := range fileCfg.Models {
			m := fileCfg.Models[i]
			if m.Connection == "" && m.ID == rawModel {
				cp := m
				entry = &cp
				break
			}
		}
	}
	if entry != nil {
		if err := entry.ValidateOutput(); err != nil {
			return ResolvedLLM{}, err
		}
		explicitProv, baseURL, protocol := entryRouting(*entry, fileCfg.BaseURL, fileCfg.Protocol, r.env)
		// A settings-only entry follows the live gateway, including CLI/SDK overrides.
		if rawProvider == "" && entry.Provider == "" && entry.BaseURL == "" && entry.Protocol == "" {
			switch {
			case parent.BaseURL != "":
				explicitProv, baseURL, protocol = parent.ProviderName, parent.BaseURL, parent.Protocol
				if strings.TrimRight(baseURL, "/") == strings.TrimRight(fileCfg.BaseURL, "/") {
					protocol = firstNonEmptyTrimmed(protocol, fileCfg.Protocol)
				}
			case parent.ProviderExplicit:
				explicitProv, baseURL, protocol = parent.ProviderName, "", parent.Protocol
			case parent.Protocol != "":
				explicitProv, baseURL, protocol = "", "", parent.Protocol
			}
		}
		if rawProvider != "" {
			explicitProv = rawProvider
		}
		prov, resolvedName, err := provider.ResolveProvider(entry.RequestModel(), baseURL, protocol, explicitProv, r.env)
		if err != nil {
			if override == nil {
				return ResolvedLLM{}, err
			}
			resolvedName = firstNonEmptyTrimmed(explicitProv, "test")
		}
		modelID := provider.ResolvedModelID(prov, resolvedName, provider.CanonicalizeModel(entry.RequestModel()))
		if think == "" && entry.ThinkingLevel != "" {
			if th, terr := parseThinkingLevel(entry.ThinkingLevel); terr == nil {
				think = th
			}
		}
		if think == "" {
			think = parent.ThinkingLevel
		}
		cw, _ := entry.ContextWindow.ResolveContextWindow()
		if cw <= 0 {
			cw = provider.LookupPresetContextWindow(resolvedName, modelID)
		}
		res := ResolvedLLM{
			Model:           modelID,
			ProviderName:    resolvedName,
			BaseURL:         baseURL,
			Protocol:        protocol,
			ThinkingLevel:   think,
			ContextWindow:   cw,
			MaxOutputTokens: entry.MaxOutputTokens,
			ServiceTier:     entry.ServiceTier,
			Entry:           cloneEntryPtr(entry),
			Source:          firstNonEmptyTrimmed(source, "model:"+entry.ID),
		}
		keyFn, kerr := r.entryOrProviderKey(*entry, resolvedName, baseURL, parent, override)
		if kerr != nil {
			return ResolvedLLM{}, kerr
		}
		res.GetAPIKey = keyFn
		res.Stream = r.buildStream(res, prov, override)
		if res.ContextWindow <= 0 {
			res.ContextWindow = 128000
		}
		return res, nil
	}

	modelID := provider.CanonicalizeModel(rawModel)
	if modelID == "" && rawProvider != "" {
		modelID = provider.CanonicalizeModel(rawProvider)
	}
	if modelID == "" {
		return ResolvedLLM{}, fmt.Errorf("model override %q did not resolve to a model id", rawModel)
	}

	baseURL, protocol := "", ""
	if rawProvider != "" && strings.EqualFold(rawProvider, parent.ProviderName) {
		baseURL, protocol = parent.BaseURL, parent.Protocol
	} else if rawProvider == "" && parent.BaseURL != "" {
		if modelID == parent.Model || r.infersSameProvider(modelID, parent.ProviderName) {
			baseURL, protocol = parent.BaseURL, parent.Protocol
		}
	}
	prov, resolvedName, err := provider.ResolveProvider(modelID, baseURL, protocol, rawProvider, r.env)
	if err != nil {
		if override == nil {
			return ResolvedLLM{}, err
		}
		resolvedName = firstNonEmptyTrimmed(rawProvider, parent.ProviderName, "test")
	}
	wireModel := provider.ResolvedModelID(prov, resolvedName, modelID)
	if think == "" {
		think = parent.ThinkingLevel
	}
	cw := provider.LookupPresetContextWindow(resolvedName, wireModel)
	if modelID == parent.Model && parent.ContextWindow > 0 {
		cw = parent.ContextWindow
	}
	if cw <= 0 {
		cw = 128000
	}
	res := ResolvedLLM{
		Model:         wireModel,
		ProviderName:  resolvedName,
		BaseURL:       baseURL,
		Protocol:      protocol,
		ThinkingLevel: think,
		ContextWindow: cw,
		Source:        firstNonEmptyTrimmed(source, "provider:"+resolvedName),
	}
	keyFn, kerr := r.keyResolverFor(resolvedName, baseURL, parent, override)
	if kerr != nil {
		return ResolvedLLM{}, kerr
	}
	res.GetAPIKey = keyFn
	res.Stream = r.buildStream(res, prov, override)
	return res, nil
}

func (r *LLMResolver) buildStream(res ResolvedLLM, prov provider.Provider, override func(ResolvedLLM) provider.StreamFn) provider.StreamFn {
	if override != nil {
		return override(res)
	}
	if prov == nil {
		return nil
	}
	return res.outputStream(provider.StreamFnFromProvider(prov))
}

func (r ResolvedLLM) outputStream(base provider.StreamFn) provider.StreamFn {
	if base == nil {
		return nil
	}
	n, tier := r.MaxOutputTokens, r.ServiceTier
	if n == 0 && tier == "" {
		return base
	}
	return func(ctx context.Context, model string, lc provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		if n > 0 {
			// The connection's model cap is an upper bound: a caller asking for
			// a smaller budget (bounded reviewer or hook calls) keeps it.
			if cfg.MaxOutputTokens <= 0 || cfg.MaxOutputTokens > n {
				cfg.MaxOutputTokens = n
			}
			extra := make(map[string]any, len(cfg.Extra)+1)
			for k, v := range cfg.Extra {
				extra[k] = v
			}
			extra["max_tokens"] = cfg.MaxOutputTokens
			cfg.Extra = extra
		}
		if tier != "" {
			cfg.ServiceTier = tier
		}
		return base(ctx, model, lc, cfg)
	}
}

func (r *LLMResolver) entryOrProviderKey(entry pubconfig.ModelEntry, resolvedName, baseURL string, parent ParentLLM, override func(ResolvedLLM) provider.StreamFn) (func(context.Context, string) string, error) {
	if credRef := strings.TrimSpace(entry.Credential); credRef != "" {
		key, err := provider.ResolveCredentialReference(provider.CredentialFilePath(), credRef)
		if err != nil && override == nil {
			return nil, fmt.Errorf("model %q: credential %q: %w", entry.ID, credRef, err)
		}
		keyCopy := key
		return func(context.Context, string) string { return keyCopy }, nil
	}
	return r.keyResolverFor(resolvedName, baseURL, parent, override)
}

func (r *LLMResolver) keyResolverFor(resolvedName, baseURL string, parent ParentLLM, override func(ResolvedLLM) provider.StreamFn) (func(context.Context, string) string, error) {
	// Reuse parent credentials ONLY when both target and parent point at the
	// exact same endpoint (both default/empty, or identical custom base URLs).
	// Otherwise fall back strictly to this provider's own env key so a parent
	// gateway key can never travel to the official endpoint or another gateway.
	sameEndpoint := strings.EqualFold(resolvedName, parent.ProviderName) &&
		strings.TrimRight(strings.TrimSpace(baseURL), "/") == strings.TrimRight(strings.TrimSpace(parent.BaseURL), "/")
	envKey := r.envAPIKey(resolvedName)
	if sameEndpoint && parent.GetAPIKey != nil {
		return parent.GetAPIKey, nil
	}
	if override == nil && requiresAPIKey(resolvedName) && envKey == "" {
		return nil, fmt.Errorf("model provider %q: missing API key (set env or credential for provider %s)", resolvedName, resolvedName)
	}
	return func(context.Context, string) string { return envKey }, nil
}

func (r *LLMResolver) envAPIKey(providerName string) string {
	spec, ok := provider.LookupProviderSpec(providerName)
	if !ok {
		return ""
	}
	for _, ev := range spec.EnvVars {
		if v := strings.TrimSpace(r.env(ev)); v != "" {
			return v
		}
	}
	return ""
}

func (r *LLMResolver) infersSameProvider(modelID, parentProvider string) bool {
	if parentProvider == "" {
		return false
	}
	if p, ok := provider.InferProviderFromModel(modelID); ok {
		return strings.EqualFold(p, parentProvider)
	}
	return false
}

func entryRouting(entry pubconfig.ModelEntry, defaultBaseURL, defaultProtocol string, env func(string) string) (providerName, baseURL, protocol string) {
	if entry.Connection != "" {
		return entry.Provider, entry.BaseURL, entry.Protocol
	}
	if p := strings.TrimSpace(entry.Provider); p != "" {
		return p, strings.TrimSpace(entry.BaseURL), strings.TrimSpace(entry.Protocol)
	}
	if strings.TrimSpace(entry.BaseURL) != "" || strings.TrimSpace(entry.Protocol) != "" {
		return "", firstNonEmptyTrimmed(entry.BaseURL, defaultBaseURL), firstNonEmptyTrimmed(entry.Protocol, defaultProtocol)
	}
	if provider.IsBuiltinModelID(entry.ID, env) {
		return "", "", ""
	}
	return "", strings.TrimSpace(defaultBaseURL), strings.TrimSpace(defaultProtocol)
}

func splitModelEffort(spec string) (string, agentcore.ThinkingLevel, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", "", nil
	}
	idx := strings.LastIndexByte(spec, '@')
	if idx < 0 {
		return spec, "", nil
	}
	left := strings.TrimSpace(spec[:idx])
	right := strings.TrimSpace(spec[idx+1:])
	if left == "" || right == "" {
		return spec, "", nil
	}
	th, err := parseThinkingLevel(right)
	if err != nil {
		return "", "", err
	}
	return left, th, nil
}

func parseThinkingLevel(s string) (agentcore.ThinkingLevel, error) {
	v, err := pubconfig.ParseThinkingLevel(strings.ToLower(strings.TrimSpace(s)))
	if err != nil {
		return "", err
	}
	if v == "" {
		return "", nil
	}
	return agentcore.ThinkingLevel(v), nil
}

func lookupFold(m map[string]string, key string) (string, bool) {
	if len(m) == 0 || strings.TrimSpace(key) == "" {
		return "", false
	}
	if v, ok := m[key]; ok {
		return v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

func lookupConnection(m map[string]pubconfig.Connection, name string) (pubconfig.Connection, string, bool) {
	if len(m) == 0 || strings.TrimSpace(name) == "" {
		return pubconfig.Connection{}, "", false
	}
	if c, ok := m[name]; ok {
		return c, name, true
	}
	for k, c := range m {
		if strings.EqualFold(k, name) {
			return c, k, true
		}
	}
	return pubconfig.Connection{}, "", false
}

func cloneEntryPtr(m *pubconfig.ModelEntry) *pubconfig.ModelEntry {
	if m == nil {
		return nil
	}
	cp := *m
	return &cp
}

func requiresAPIKey(providerName string) bool {
	switch strings.ToLower(strings.TrimSpace(providerName)) {
	case "", "ollama":
		return false
	default:
		return true
	}
}

func missingKeyError(connName, providerName, modelID string) error {
	spec, ok := provider.LookupProviderSpec(providerName)
	if ok && len(spec.EnvVars) > 0 {
		return fmt.Errorf("connection %q (model %s): missing API key; set credential on connection or export $%s", connName, modelID, strings.Join(spec.EnvVars, " or $"))
	}
	return fmt.Errorf("connection %q (provider %s, model %s): missing API key", connName, providerName, modelID)
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
