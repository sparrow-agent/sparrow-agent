package session

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ToolSetCustomType is the EntryTypeCustom discriminator used to persist
// dynamic active tool-set updates along a session branch.
const ToolSetCustomType = "sparrow.tool_set"

// PlanStateCustomType is the EntryTypeCustom discriminator used to persist
// collaboration mode and plan draft state along a session branch.
const PlanStateCustomType = "sparrow.plan_state"

type toolSetPayload struct {
	Tools []string `json:"tools"`
}

// PathToLeaf walks the ParentID chain starting from leafID back to its root and
// returns the entries in root -> leaf order. An empty or unknown leafID returns
// nil. Missing parents or cycles terminate the walk safely at the last valid
// ancestor.
func PathToLeaf(entries []Entry, leafID string) []Entry {
	if leafID == "" {
		return nil
	}
	byID := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}
	var rev []Entry
	seen := make(map[string]bool, len(entries))
	for id := leafID; id != ""; {
		e, ok := byID[id]
		if !ok || seen[id] {
			break
		}
		seen[id] = true
		rev = append(rev, e)
		id = e.ParentID
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func activeLeaf(header Header, entries []Entry) string {
	if len(entries) == 0 {
		return ""
	}
	tip := entries[len(entries)-1].ID
	if header.SelectedAt != "" && header.SelectedAt == tip {
		return header.ActiveLeaf
	}
	return tip
}

// ResolveBranchEntries reconstructs the linear branch ending at leafEntryID
// (defaulting to the selected leaf or last entry when leafEntryID == ""), computes the active
// model/provider/thinking configuration, and applies non-destructive compaction
// cutoff from the last compaction entry along the branch.
func ResolveBranchEntries(header Header, entries []Entry, leafEntryID string) (*BranchResolution, error) {
	if len(entries) == 0 {
		if leafEntryID != "" {
			return nil, fmtEntryNotFound(leafEntryID)
		}
		return &BranchResolution{
			ActiveModel:         header.Model,
			ActiveModelAlias:    header.ModelAlias,
			ActiveProvider:      header.Provider,
			ActiveThinkingLevel: header.ThinkingLevel,
			ActiveTools:         append([]string(nil), header.ActiveTools...),
			HasActiveTools:      header.ActiveTools != nil || header.HasActiveTools,
		}, nil
	}

	targetLeaf := leafEntryID
	if targetLeaf == "" {
		targetLeaf = activeLeaf(header, entries)
	}
	if targetLeaf != "" {
		found := false
		for _, e := range entries {
			if e.ID == targetLeaf {
				found = true
				break
			}
		}
		if !found {
			return nil, fmtEntryNotFound(targetLeaf)
		}
	}

	path := PathToLeaf(entries, targetLeaf)
	model := header.Model
	modelAlias := header.ModelAlias
	prov := header.Provider
	thinking := header.ThinkingLevel
	var activeTools []string
	hasActiveTools := false
	if header.ActiveTools != nil || header.HasActiveTools {
		activeTools = append([]string(nil), header.ActiveTools...)
		hasActiveTools = true
	}

	lastCompactionIdx := -1
	for i, e := range path {
		switch e.Type {
		case EntryTypeModelChange:
			if e.ModelChange != nil {
				model = e.ModelChange.Model
				modelAlias = e.ModelChange.ModelAlias
				if e.ModelChange.Provider != "" {
					prov = e.ModelChange.Provider
				}
			}
		case EntryTypeThinkingLevelChange:
			if e.ThinkingLevelChange != nil && e.ThinkingLevelChange.Level != "" {
				thinking = e.ThinkingLevelChange.Level
			}
		case EntryTypeCustom:
			if e.Custom != nil && e.Custom.CustomType == ToolSetCustomType && len(e.Custom.Data) > 0 {
				var p toolSetPayload
				if err := json.Unmarshal(e.Custom.Data, &p); err == nil {
					if p.Tools == nil {
						activeTools = []string{}
					} else {
						activeTools = append([]string(nil), p.Tools...)
					}
					hasActiveTools = true
				}
			}
		case EntryTypeCompaction:
			lastCompactionIdx = i
		}
	}

	var contextEntries []Entry
	if lastCompactionIdx < 0 {
		for _, e := range path {
			if isContextBearing(e.Type) {
				contextEntries = append(contextEntries, cloneEntry(e))
			}
		}
	} else {
		c := path[lastCompactionIdx]
		keptStart := lastCompactionIdx
		if c.Compaction != nil && c.Compaction.FirstKeptEntryID != "" {
			for i := 0; i < lastCompactionIdx; i++ {
				if path[i].ID == c.Compaction.FirstKeptEntryID {
					keptStart = i
					break
				}
			}
		}
		contextEntries = append(contextEntries, cloneEntry(c))
		for i := keptStart; i < lastCompactionIdx; i++ {
			if isMessageOrBranchSummary(path[i].Type) {
				contextEntries = append(contextEntries, cloneEntry(path[i]))
			}
		}
		for i := lastCompactionIdx + 1; i < len(path); i++ {
			if isMessageOrBranchSummary(path[i].Type) {
				contextEntries = append(contextEntries, cloneEntry(path[i]))
			}
		}
	}

	return &BranchResolution{
		LeafID:              targetLeaf,
		Path:                cloneEntries(path),
		ContextEntries:      contextEntries,
		ActiveModel:         model,
		ActiveModelAlias:    modelAlias,
		ActiveProvider:      prov,
		ActiveThinkingLevel: thinking,
		ActiveTools:         activeTools,
		HasActiveTools:      hasActiveTools,
	}, nil
}

func isContextBearing(t EntryType) bool {
	return t == EntryTypeMessage || t == EntryTypeCompaction || t == EntryTypeBranchSummary
}

func isMessageOrBranchSummary(t EntryType) bool {
	return t == EntryTypeMessage || t == EntryTypeBranchSummary
}

// CollectAbandonedBranch returns the entries on the abandoned branch from
// oldLeafID back to (but excluding) the lowest common ancestor with
// targetLeafID, in chronological order.
func CollectAbandonedBranch(entries []Entry, oldLeafID, targetLeafID string) []Entry {
	if oldLeafID == "" || oldLeafID == targetLeafID {
		return nil
	}
	byID := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}

	targetAncestors := make(map[string]bool)
	for _, e := range PathToLeaf(entries, targetLeafID) {
		targetAncestors[e.ID] = true
	}

	var rev []Entry
	seen := make(map[string]bool)
	for id := oldLeafID; id != ""; {
		if targetAncestors[id] || seen[id] {
			break
		}
		e, ok := byID[id]
		if !ok {
			break
		}
		seen[id] = true
		rev = append(rev, cloneEntry(e))
		id = e.ParentID
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// GroupByCwd groups summaries by normalized working directory, sorting sessions
// within each group by UpdatedAt descending and groups by their latest session's
// UpdatedAt descending (sessions with an empty Cwd are placed in the final "" group).
func GroupByCwd(summaries []Summary) []ProjectGroup {
	if len(summaries) == 0 {
		return nil
	}
	type bucket struct {
		displayCwd string
		sessions   []Summary
	}
	byKey := make(map[string]*bucket)
	var keys []string

	for _, s := range summaries {
		key := normalizeCwd(s.Cwd)
		b, ok := byKey[key]
		if !ok {
			display := s.Cwd
			if display != "" {
				display = filepath.Clean(display)
			}
			b = &bucket{displayCwd: display}
			byKey[key] = b
			keys = append(keys, key)
		}
		b.sessions = append(b.sessions, s)
	}

	groups := make([]ProjectGroup, 0, len(keys))
	for _, k := range keys {
		b := byKey[k]
		sortSummariesDesc(b.sessions)
		groups = append(groups, ProjectGroup{
			Cwd:      b.displayCwd,
			Sessions: b.sessions,
		})
	}

	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].Cwd == "" && groups[j].Cwd != "" {
			return false
		}
		if groups[i].Cwd != "" && groups[j].Cwd == "" {
			return true
		}
		ti := groups[i].Sessions[0].UpdatedAt
		tj := groups[j].Sessions[0].UpdatedAt
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return groups[i].Cwd < groups[j].Cwd
	})

	return groups
}

func sortSummariesDesc(summaries []Summary) {
	sort.SliceStable(summaries, func(i, j int) bool {
		if !summaries[i].UpdatedAt.Equal(summaries[j].UpdatedAt) {
			return summaries[i].UpdatedAt.After(summaries[j].UpdatedAt)
		}
		return summaries[i].ID > summaries[j].ID
	})
}

func deriveSummary(header Header, entries []Entry, fileModTime time.Time) Summary {
	msgCount := 0
	var firstUserText string
	for _, e := range entries {
		if e.Type == EntryTypeMessage && e.Message != nil {
			msgCount++
			if firstUserText == "" && e.Message.Role == RoleUser {
				firstUserText = strings.TrimSpace(e.Message.Text())
			}
		}
	}

	title := header.Title
	if title == "" {
		if firstUserText != "" {
			title = truncateTitle(firstUserText, 80)
		} else {
			title = header.ID
		}
	}

	leafID := activeLeaf(header, entries)

	model := header.Model
	prov := header.Provider
	thinking := header.ThinkingLevel
	if res, err := ResolveBranchEntries(header, entries, leafID); err == nil && res != nil {
		model = res.ActiveModel
		prov = res.ActiveProvider
		thinking = res.ActiveThinkingLevel
	}

	updatedAt := header.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = header.CreatedAt
	}
	for _, e := range entries {
		if e.Timestamp.After(updatedAt) {
			updatedAt = e.Timestamp
		}
	}
	if updatedAt.IsZero() && !fileModTime.IsZero() {
		updatedAt = fileModTime.UTC()
	}

	return Summary{
		ID:            header.ID,
		Title:         title,
		Cwd:           header.Cwd,
		Model:         model,
		Provider:      prov,
		ThinkingLevel: thinking,
		ParentSession: header.ParentSession,
		CreatedAt:     header.CreatedAt,
		UpdatedAt:     updatedAt,
		MessageCount:  msgCount,
		EntryCount:    len(entries),
		LeafID:        leafID,
	}
}

func truncateTitle(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

func normalizeCwd(cwd string) string {
	if cwd == "" {
		return ""
	}
	cleaned := filepath.Clean(cwd)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return resolved
	}
	return cleaned
}
