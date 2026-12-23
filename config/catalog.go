package config

import (
	"sort"
	"strings"
	"sync"

	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// ModelFilter narrows and sorts Catalog queries.
type ModelFilter struct {
	// Query performs case-insensitive graded fuzzy/substring matching against
	// ID, Label, Provider, Badge, and Tags.
	Query string
	// Provider restricts results to an exact provider name (case-insensitive).
	Provider string
	// Badge restricts results to an exact badge (case-insensitive).
	Badge string
}

// Catalog aggregates built-in presets, user-configured [[models]], and optional
// discovered remote models with deterministic rank-first ordering.
// Safe for concurrent use by multiple goroutines.
type Catalog struct {
	mu            sync.RWMutex
	userModels    []ModelEntry
	discovered    map[string][]ModelEntry
	providerOrder map[string]int
}

// NewCatalog builds a Catalog seeded with built-in presets and userModels.
func NewCatalog(userModels []ModelEntry) *Catalog {
	order := make(map[string]int, len(provider.PresetProviders))
	for i, p := range provider.PresetProviders {
		order[strings.ToLower(p.Name)] = i
	}
	var copied []ModelEntry
	if len(userModels) > 0 {
		copied = make([]ModelEntry, 0, len(userModels))
		for _, m := range userModels {
			if strings.TrimSpace(m.ID) == "" {
				continue
			}
			copied = append(copied, cloneModelEntry(m))
		}
	}
	return &Catalog{
		userModels:    copied,
		discovered:    make(map[string][]ModelEntry),
		providerOrder: order,
	}
}

// MergeDiscovered replaces the discovered model list for providerName.
func (c *Catalog) MergeDiscovered(providerName string, entries []ModelEntry) {
	key := strings.ToLower(strings.TrimSpace(providerName))
	copied := make([]ModelEntry, 0, len(entries))
	for _, e := range entries {
		if strings.TrimSpace(e.ID) == "" {
			continue
		}
		cp := cloneModelEntry(e)
		cp.ID = strings.TrimSpace(cp.ID)
		if strings.TrimSpace(cp.Provider) == "" && strings.TrimSpace(providerName) != "" {
			cp.Provider = strings.TrimSpace(providerName)
		}
		if strings.TrimSpace(cp.Badge) == "" && isLocalProvider(cp.Provider) {
			cp.Badge = "local"
		}
		copied = append(copied, cp)
	}
	c.mu.Lock()
	c.discovered[key] = copied
	c.mu.Unlock()
}

type mergedEntry struct {
	entry     ModelEntry
	isUser    bool
	userIndex int
	layer     int // 0=preset, 1=discovered, 2=user
}

func (c *Catalog) buildMergedLocked() []mergedEntry {
	byKey := make(map[string]*mergedEntry)
	order := make([]string, 0, len(provider.PresetCatalog)+len(c.userModels))

	upsert := func(k string, incoming ModelEntry, layer int, isUser bool, userIdx int) {
		existing, ok := byKey[k]
		if !ok {
			byKey[k] = &mergedEntry{
				entry:     cloneModelEntry(incoming),
				isUser:    isUser,
				userIndex: userIdx,
				layer:     layer,
			}
			order = append(order, k)
			return
		}
		if layer >= existing.layer {
			existing.entry = mergeModelFields(incoming, existing.entry)
			existing.layer = layer
			if isUser && !existing.isUser {
				existing.isUser = true
				existing.userIndex = userIdx
			}
		} else {
			existing.entry = mergeModelFields(existing.entry, incoming)
		}
	}

	// Layer 0: built-in presets.
	for _, p := range provider.PresetCatalog {
		e := ModelEntry{
			ID:       p.ID,
			Label:    p.DisplayName,
			Badge:    "preset",
			Provider: p.Provider,
		}
		if p.ContextWindow > 0 {
			e.ContextWindow = IntVal(p.ContextWindow)
		}
		upsert(catalogKey(p.Provider, p.ID), e, 0, false, -1)
	}

	// Layer 1: discovered remote/local models.
	discKeys := make([]string, 0, len(c.discovered))
	for k := range c.discovered {
		discKeys = append(discKeys, k)
	}
	sort.Strings(discKeys)
	for _, dk := range discKeys {
		for _, e := range c.discovered[dk] {
			upsert(catalogKey(e.Provider, e.ID), e, 1, false, -1)
		}
	}

	// Layer 2: user [[models]] (highest priority).
	for i, raw := range c.userModels {
		e := cloneModelEntry(raw)
		e.ID = strings.TrimSpace(e.ID)
		e.Label = strings.TrimSpace(e.Label)
		e.Badge = strings.TrimSpace(e.Badge)
		e.Provider = strings.TrimSpace(e.Provider)
		e.BaseURL = strings.TrimSpace(e.BaseURL)
		e.Protocol = strings.TrimSpace(e.Protocol)
		e.Credential = strings.TrimSpace(e.Credential)
		e.ThinkingLevel = strings.TrimSpace(e.ThinkingLevel)
		if e.ContextWindow.Set && !e.ContextWindow.IsInt {
			e.ContextWindow.Str = strings.TrimSpace(e.ContextWindow.Str)
			if e.ContextWindow.Str == "" {
				e.ContextWindow = IntOrString{}
			}
		}
		// Match bare user entry (no provider, no custom base_url) to a built-in
		// preset by ID so missing Provider/Label/ContextWindow are inherited.
		if e.Provider == "" && e.BaseURL == "" {
			if preset, ok := provider.LookupPreset(e.ID); ok {
				e.Provider = preset.Provider
			}
		}
		if e.Badge == "" {
			e.Badge = "custom"
		}
		upsert(catalogKey(e.Provider, e.ID), e, 2, true, i)
	}

	out := make([]mergedEntry, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	return out
}

func mergeModelFields(high, low ModelEntry) ModelEntry {
	out := cloneModelEntry(high)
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
	if strings.TrimSpace(out.Provider) == "" {
		out.Provider = low.Provider
	}
	if strings.TrimSpace(out.BaseURL) == "" {
		out.BaseURL = low.BaseURL
	}
	if strings.TrimSpace(out.Protocol) == "" {
		out.Protocol = low.Protocol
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
		cp := *low.Compaction
		out.Compaction = &cp
	}
	if out.ImageLimits == nil && low.ImageLimits != nil {
		cp := *low.ImageLimits
		out.ImageLimits = &cp
	}
	return out
}

func (c *Catalog) compareDefault(a, b mergedEntry) int {
	if a.entry.Rank != b.entry.Rank {
		if a.entry.Rank > b.entry.Rank {
			return -1
		}
		return 1
	}
	if a.isUser != b.isUser {
		if a.isUser {
			return -1
		}
		return 1
	}
	if a.isUser && b.isUser && a.userIndex != b.userIndex {
		if a.userIndex < b.userIndex {
			return -1
		}
		return 1
	}
	pa := c.providerRank(a.entry.Provider)
	pb := c.providerRank(b.entry.Provider)
	if pa != pb {
		if pa < pb {
			return -1
		}
		return 1
	}
	if a.entry.ID != b.entry.ID {
		if a.entry.ID < b.entry.ID {
			return -1
		}
		return 1
	}
	if a.entry.Provider < b.entry.Provider {
		return -1
	}
	if a.entry.Provider > b.entry.Provider {
		return 1
	}
	return 0
}

func (c *Catalog) providerRank(prov string) int {
	if idx, ok := c.providerOrder[strings.ToLower(strings.TrimSpace(prov))]; ok {
		return idx
	}
	return len(c.providerOrder)
}

// List returns matching models ordered by rank/score and default catalog order.
func (c *Catalog) List(filter ModelFilter) []ModelEntry {
	c.mu.RLock()
	merged := c.buildMergedLocked()
	c.mu.RUnlock()

	wantProv := strings.ToLower(strings.TrimSpace(filter.Provider))
	wantBadge := strings.ToLower(strings.TrimSpace(filter.Badge))
	query := strings.ToLower(strings.TrimSpace(filter.Query))

	type scored struct {
		item  mergedEntry
		score int
	}
	matches := make([]scored, 0, len(merged))
	for _, m := range merged {
		if wantProv != "" && strings.ToLower(strings.TrimSpace(m.entry.Provider)) != wantProv {
			continue
		}
		if wantBadge != "" && strings.ToLower(strings.TrimSpace(m.entry.Badge)) != wantBadge {
			continue
		}
		score := 0
		if query != "" {
			score = scoreModelMatch(m.entry, query)
			if score == 0 {
				continue
			}
		}
		matches = append(matches, scored{item: m, score: score})
	}

	sort.SliceStable(matches, func(i, j int) bool {
		if query != "" && matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return c.compareDefault(matches[i].item, matches[j].item) < 0
	})

	out := make([]ModelEntry, len(matches))
	for i, s := range matches {
		out[i] = cloneModelEntry(s.item.entry)
	}
	return out
}

// Lookup finds a model by (provider, id). When provider is empty, returns the
// highest-priority merged entry matching id.
func (c *Catalog) Lookup(providerName, id string) (ModelEntry, bool) {
	targetID := strings.TrimSpace(id)
	if targetID == "" {
		return ModelEntry{}, false
	}
	targetProv := strings.ToLower(strings.TrimSpace(providerName))

	c.mu.RLock()
	merged := c.buildMergedLocked()
	c.mu.RUnlock()

	sort.SliceStable(merged, func(i, j int) bool {
		return c.compareDefault(merged[i], merged[j]) < 0
	})

	if targetProv != "" {
		for _, m := range merged {
			if strings.ToLower(strings.TrimSpace(m.entry.Provider)) == targetProv && m.entry.ID == targetID {
				return cloneModelEntry(m.entry), true
			}
		}
		return ModelEntry{}, false
	}
	// Prefer exact match from user-declared models, then default sorted order.
	for _, m := range merged {
		if m.entry.ID == targetID {
			return cloneModelEntry(m.entry), true
		}
	}
	return ModelEntry{}, false
}

// Default returns the first model in the default sorted catalog.
func (c *Catalog) Default() (ModelEntry, bool) {
	all := c.List(ModelFilter{})
	if len(all) == 0 {
		return ModelEntry{}, false
	}
	return all[0], true
}

func catalogKey(prov, id string) string {
	return strings.ToLower(strings.TrimSpace(prov)) + "\x00" + strings.TrimSpace(id)
}

func isLocalProvider(prov string) bool {
	switch strings.ToLower(strings.TrimSpace(prov)) {
	case "ollama", "llama.cpp", "llamacpp":
		return true
	default:
		return false
	}
}

// scoreModelMatch assigns a graded relevance score:
//
//	4 = exact ID match
//	3 = prefix match on ID, Label, Provider, Badge, or any Tag
//	2 = substring match on ID, Label, Provider, Badge, or any Tag
//	1 = ordered subsequence fuzzy match
//	0 = no match
func scoreModelMatch(m ModelEntry, query string) int {
	id := strings.ToLower(m.ID)
	if id == query {
		return 4
	}
	fields := make([]string, 0, 4+len(m.Tags))
	fields = append(fields, id, strings.ToLower(m.Label), strings.ToLower(m.Provider), strings.ToLower(m.Badge))
	for _, t := range m.Tags {
		fields = append(fields, strings.ToLower(t))
	}
	best := 0
	for _, f := range fields {
		if f == "" {
			continue
		}
		switch {
		case strings.HasPrefix(f, query):
			if best < 3 {
				best = 3
			}
		case strings.Contains(f, query):
			if best < 2 {
				best = 2
			}
		case isSubsequence(query, f):
			if best < 1 {
				best = 1
			}
		}
	}
	return best
}

func isSubsequence(needle, haystack string) bool {
	nr := []rune(needle)
	hr := []rune(haystack)
	if len(nr) == 0 {
		return true
	}
	ni := 0
	for _, r := range hr {
		if r == nr[ni] {
			ni++
			if ni == len(nr) {
				return true
			}
		}
	}
	return false
}
