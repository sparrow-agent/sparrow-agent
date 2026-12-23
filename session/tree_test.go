package session_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/session"
)

func msgEntry(id, parentID string, role session.Role, text string, ts time.Time) session.Entry {
	return session.Entry{
		ID:        id,
		ParentID:  parentID,
		Timestamp: ts,
		Type:      session.EntryTypeMessage,
		Message: &session.Message{
			Role:      role,
			Content:   []session.ContentBlock{{Type: session.ContentTypeText, Text: text}},
			Timestamp: ts.UnixMilli(),
		},
	}
}

func TestPathToLeafEdgeCases(t *testing.T) {
	now := time.Now().UTC()
	entries := []session.Entry{
		msgEntry("r", "", session.RoleUser, "root", now),
		msgEntry("c1", "r", session.RoleAssistant, "a1", now.Add(time.Second)),
		msgEntry("c2", "c1", session.RoleUser, "u2", now.Add(2*time.Second)),
		// Dangling parent & cycle
		msgEntry("orphan", "missing-parent", session.RoleUser, "orphan", now),
		msgEntry("cycA", "cycB", session.RoleUser, "a", now),
		msgEntry("cycB", "cycA", session.RoleAssistant, "b", now),
	}

	if got := session.PathToLeaf(entries, ""); got != nil {
		t.Errorf("empty leaf = %v, want nil", got)
	}
	if got := session.PathToLeaf(entries, "unknown"); got != nil {
		t.Errorf("unknown leaf = %v, want nil", got)
	}
	path := session.PathToLeaf(entries, "c2")
	if len(path) != 3 || path[0].ID != "r" || path[2].ID != "c2" {
		t.Errorf("normal path = %+v", path)
	}
	orphanPath := session.PathToLeaf(entries, "orphan")
	if len(orphanPath) != 1 || orphanPath[0].ID != "orphan" {
		t.Errorf("orphan path = %+v", orphanPath)
	}
	cycPath := session.PathToLeaf(entries, "cycA")
	if len(cycPath) != 2 || cycPath[0].ID != "cycB" || cycPath[1].ID != "cycA" {
		t.Errorf("cycle path = %+v", cycPath)
	}
}

func TestResolveBranchEntriesCompactionAndConfig(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	hdr := session.Header{
		Version:       session.SchemaVersion,
		ID:            "s1",
		Model:         "m-init",
		Provider:      "p-init",
		ThinkingLevel: "low",
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	entries := []session.Entry{
		msgEntry("e1", "", session.RoleUser, "turn1", now),
		msgEntry("e2", "e1", session.RoleAssistant, "ans1", now.Add(time.Second)),
		{
			ID:          "m1",
			ParentID:    "e2",
			Timestamp:   now.Add(2 * time.Second),
			Type:        session.EntryTypeModelChange,
			ModelChange: &session.ModelChangeData{Provider: "openai", Model: "gpt-5.4"},
		},
		msgEntry("e3", "m1", session.RoleUser, "turn2", now.Add(3*time.Second)),
		{
			ID:        "c1",
			ParentID:  "e3",
			Timestamp: now.Add(4 * time.Second),
			Type:      session.EntryTypeCompaction,
			Compaction: &session.CompactionData{
				Summary:          "sum1",
				FirstKeptEntryID: "e2",
				TokensBefore:     50000,
			},
		},
		{
			ID:                  "t1",
			ParentID:            "c1",
			Timestamp:           now.Add(5 * time.Second),
			Type:                session.EntryTypeThinkingLevelChange,
			ThinkingLevelChange: &session.ThinkingLevelChangeData{Level: "high"},
		},
		msgEntry("e4", "t1", session.RoleAssistant, "ans2", now.Add(6*time.Second)),
		// Second compaction keeping e4 onward
		{
			ID:        "c2",
			ParentID:  "e4",
			Timestamp: now.Add(7 * time.Second),
			Type:      session.EntryTypeCompaction,
			Compaction: &session.CompactionData{
				Summary:          "sum2",
				FirstKeptEntryID: "e4",
				TokensBefore:     80000,
			},
		},
		{
			ID:        "u1",
			ParentID:  "c2",
			Timestamp: now.Add(8 * time.Second),
			Type:      session.EntryTypeUsage,
			Usage:     &session.UsageEntryData{Source: "subagent", InputTokens: 100},
		},
		msgEntry("e5", "u1", session.RoleUser, "turn3", now.Add(9*time.Second)),
		// Sibling branch off e1 with branch summary
		{
			ID:            "bs1",
			ParentID:      "e1",
			Timestamp:     now.Add(10 * time.Second),
			Type:          session.EntryTypeBranchSummary,
			BranchSummary: &session.BranchSummaryData{FromID: "e5", Summary: "abandoned branch"},
		},
		msgEntry("b1", "bs1", session.RoleUser, "alt", now.Add(11*time.Second)),
	}

	// Main branch latest compaction c2 -> [c2, e4, e5]
	res, err := session.ResolveBranchEntries(hdr, entries, "e5")
	if err != nil {
		t.Fatalf("ResolveBranchEntries(e5): %v", err)
	}
	if res.ActiveModel != "gpt-5.4" || res.ActiveProvider != "openai" || res.ActiveThinkingLevel != "high" {
		t.Errorf("active config = (%s, %s, %s)", res.ActiveProvider, res.ActiveModel, res.ActiveThinkingLevel)
	}
	gotIDs := entryIDs(res.ContextEntries)
	wantIDs := []string{"c2", "e4", "e5"}
	if !equalStrings(gotIDs, wantIDs) {
		t.Errorf("context entries = %v, want %v", gotIDs, wantIDs)
	}

	// Sibling branch -> [e1, bs1, b1] with initial config
	altRes, err := session.ResolveBranchEntries(hdr, entries, "b1")
	if err != nil {
		t.Fatalf("ResolveBranchEntries(b1): %v", err)
	}
	if altRes.ActiveModel != "m-init" || altRes.ActiveThinkingLevel != "low" {
		t.Errorf("alt active config = (%s, %s)", altRes.ActiveModel, altRes.ActiveThinkingLevel)
	}
	if !equalStrings(entryIDs(altRes.ContextEntries), []string{"e1", "bs1", "b1"}) {
		t.Errorf("alt context entries = %v", entryIDs(altRes.ContextEntries))
	}

	// Unknown leaf -> ErrEntryNotFound
	if _, err := session.ResolveBranchEntries(hdr, entries, "nope"); !errors.Is(err, session.ErrEntryNotFound) {
		t.Errorf("unknown leaf err = %v, want ErrEntryNotFound", err)
	}

	// Legacy compaction without FirstKeptEntryID -> emits [c_legacy, post...]
	legacyEntries := []session.Entry{
		msgEntry("l1", "", session.RoleUser, "old", now),
		{
			ID:         "lc",
			ParentID:   "l1",
			Timestamp:  now.Add(time.Second),
			Type:       session.EntryTypeCompaction,
			Compaction: &session.CompactionData{Summary: "legacy"},
		},
		msgEntry("l2", "lc", session.RoleUser, "new", now.Add(2*time.Second)),
	}
	legRes, err := session.ResolveBranchEntries(hdr, legacyEntries, "")
	if err != nil {
		t.Fatalf("legacy ResolveBranchEntries: %v", err)
	}
	if !equalStrings(entryIDs(legRes.ContextEntries), []string{"lc", "l2"}) {
		t.Errorf("legacy context = %v, want [lc l2]", entryIDs(legRes.ContextEntries))
	}

	// Missing FirstKeptEntryID falls back to compaction node only + post
	missingKept := []session.Entry{
		msgEntry("k1", "", session.RoleUser, "old", now),
		{
			ID:         "kc",
			ParentID:   "k1",
			Timestamp:  now.Add(time.Second),
			Type:       session.EntryTypeCompaction,
			Compaction: &session.CompactionData{Summary: "kc", FirstKeptEntryID: "nonexistent"},
		},
		msgEntry("k2", "kc", session.RoleUser, "after", now.Add(2*time.Second)),
	}
	mkRes, err := session.ResolveBranchEntries(hdr, missingKept, "")
	if err != nil {
		t.Fatalf("missing kept ResolveBranchEntries: %v", err)
	}
	if !equalStrings(entryIDs(mkRes.ContextEntries), []string{"kc", "k2"}) {
		t.Errorf("missing kept context = %v, want [kc k2]", entryIDs(mkRes.ContextEntries))
	}
}

func TestCollectAbandonedBranch(t *testing.T) {
	now := time.Now().UTC()
	// Tree: r -> a1 -> a2 -> a3
	//         \-> b1 -> b2
	entries := []session.Entry{
		msgEntry("r", "", session.RoleUser, "root", now),
		msgEntry("a1", "r", session.RoleAssistant, "a1", now),
		msgEntry("a2", "a1", session.RoleUser, "a2", now),
		msgEntry("a3", "a2", session.RoleAssistant, "a3", now),
		msgEntry("b1", "r", session.RoleUser, "b1", now),
		msgEntry("b2", "b1", session.RoleAssistant, "b2", now),
	}

	ab := session.CollectAbandonedBranch(entries, "a3", "b2")
	if !equalStrings(entryIDs(ab), []string{"a1", "a2", "a3"}) {
		t.Errorf("CollectAbandonedBranch(a3->b2) = %v, want [a1 a2 a3]", entryIDs(ab))
	}
	abBack := session.CollectAbandonedBranch(entries, "a3", "a1")
	if !equalStrings(entryIDs(abBack), []string{"a2", "a3"}) {
		t.Errorf("CollectAbandonedBranch(a3->a1) = %v, want [a2 a3]", entryIDs(abBack))
	}
	if got := session.CollectAbandonedBranch(entries, "a3", "a3"); got != nil {
		t.Errorf("same leaf = %v, want nil", got)
	}
	if got := session.CollectAbandonedBranch(entries, "", "b2"); got != nil {
		t.Errorf("empty oldLeaf = %v, want nil", got)
	}
}

func TestGroupByCwd(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	sums := []session.Summary{
		{ID: "u1", Cwd: "", UpdatedAt: t0.Add(5 * time.Hour)},
		{ID: "p1a", Cwd: "/proj/a", UpdatedAt: t0.Add(1 * time.Hour)},
		{ID: "p1b", Cwd: "/proj/a", UpdatedAt: t0.Add(3 * time.Hour)},
		{ID: "p2a", Cwd: "/proj/b", UpdatedAt: t0.Add(4 * time.Hour)},
	}
	groups := session.GroupByCwd(sums)
	if len(groups) != 3 {
		t.Fatalf("groups = %d, want 3", len(groups))
	}
	if groups[0].Cwd != "/proj/b" || groups[1].Cwd != "/proj/a" || groups[2].Cwd != "" {
		t.Errorf("group order = [%q, %q, %q]", groups[0].Cwd, groups[1].Cwd, groups[2].Cwd)
	}
	if groups[1].Sessions[0].ID != "p1b" || groups[1].Sessions[1].ID != "p1a" {
		t.Errorf("proj/a order = [%s, %s]", groups[1].Sessions[0].ID, groups[1].Sessions[1].ID)
	}
}

func TestResolveBranchEntriesModelAliasPropagationAndClearing(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	hdr := session.Header{
		Version:    session.SchemaVersion,
		ID:         "alias-sess",
		Model:      "claude-fable-5-2",
		ModelAlias: "anthropic",
		Provider:   "anthropic",
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	// Empty entries inherits header ModelAlias.
	emptyRes, err := session.ResolveBranchEntries(hdr, nil, "")
	if err != nil {
		t.Fatalf("empty ResolveBranchEntries: %v", err)
	}
	if emptyRes.ActiveModel != "claude-fable-5-2" || emptyRes.ActiveModelAlias != "anthropic" {
		t.Fatalf("empty branch active = (%q, %q), want (claude-fable-5-2, anthropic)", emptyRes.ActiveModel, emptyRes.ActiveModelAlias)
	}

	entries := []session.Entry{
		msgEntry("u1", "", session.RoleUser, "start", now),
		{
			ID:        "m-alias",
			ParentID:  "u1",
			Timestamp: now.Add(time.Second),
			Type:      session.EntryTypeModelChange,
			ModelChange: &session.ModelChangeData{
				Provider:   "minimax-cn",
				Model:      "custom-m",
				ModelAlias: "minimax-cn/custom-m",
			},
		},
		msgEntry("u2", "m-alias", session.RoleUser, "alias turn", now.Add(2*time.Second)),
		{
			ID:        "m-canon",
			ParentID:  "u2",
			Timestamp: now.Add(3 * time.Second),
			Type:      session.EntryTypeModelChange,
			ModelChange: &session.ModelChangeData{
				Provider: "openai",
				Model:    "gpt-5.4",
			},
		},
		msgEntry("u3", "m-canon", session.RoleUser, "canon turn", now.Add(4*time.Second)),
		// Sibling branch off u1 stays on header alias.
		msgEntry("b1", "u1", session.RoleUser, "header branch", now.Add(5*time.Second)),
	}

	resHeader, err := session.ResolveBranchEntries(hdr, entries, "b1")
	if err != nil {
		t.Fatalf("ResolveBranchEntries(b1): %v", err)
	}
	if resHeader.ActiveModelAlias != "anthropic" {
		t.Errorf("b1 ActiveModelAlias = %q, want anthropic", resHeader.ActiveModelAlias)
	}

	resAlias, err := session.ResolveBranchEntries(hdr, entries, "u2")
	if err != nil {
		t.Fatalf("ResolveBranchEntries(u2): %v", err)
	}
	if resAlias.ActiveModel != "custom-m" || resAlias.ActiveModelAlias != "minimax-cn/custom-m" {
		t.Errorf("u2 active = (%q, %q), want (custom-m, minimax-cn/custom-m)", resAlias.ActiveModel, resAlias.ActiveModelAlias)
	}

	// Switching to a canonical model (empty ModelAlias) must clear the prior alias.
	resCanon, err := session.ResolveBranchEntries(hdr, entries, "u3")
	if err != nil {
		t.Fatalf("ResolveBranchEntries(u3): %v", err)
	}
	if resCanon.ActiveModel != "gpt-5.4" || resCanon.ActiveModelAlias != "" {
		t.Errorf("u3 active = (%q, %q), want (gpt-5.4, \"\")", resCanon.ActiveModel, resCanon.ActiveModelAlias)
	}

	// JSONL round-trip preserves modelAlias when set and omits it when empty.
	var buf bytes.Buffer
	if err := session.WriteJSONL(&buf, hdr, entries); err != nil {
		t.Fatalf("WriteJSONL: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if !strings.Contains(lines[0], `"modelAlias":"anthropic"`) {
		t.Errorf("header JSON missing modelAlias: %s", lines[0])
	}
	if !strings.Contains(lines[2], `"modelAlias":"minimax-cn/custom-m"`) {
		t.Errorf("alias model_change JSON missing modelAlias: %s", lines[2])
	}
	if strings.Contains(lines[4], `"modelAlias"`) {
		t.Errorf("canonical model_change JSON should omit modelAlias: %s", lines[4])
	}
	gotHdr, gotEntries, err := session.ReadJSONL(&buf)
	if err != nil {
		t.Fatalf("ReadJSONL: %v", err)
	}
	if gotHdr.ModelAlias != "anthropic" || gotEntries[1].ModelChange.ModelAlias != "minimax-cn/custom-m" || gotEntries[3].ModelChange.ModelAlias != "" {
		t.Errorf("round-trip aliases = (%q, %q, %q)", gotHdr.ModelAlias, gotEntries[1].ModelChange.ModelAlias, gotEntries[3].ModelChange.ModelAlias)
	}

	// Canonical header omits modelAlias; legacy JSONL without modelAlias decodes cleanly.
	canonJSON := `{"version":4,"id":"legacy","createdAt":"2026-12-23T12:00:00Z","updatedAt":"2026-12-23T12:00:00Z","model":"gpt-5.4","provider":"openai"}` + "\n"
	legHdr, _, err := session.ReadJSONL(strings.NewReader(canonJSON))
	if err != nil {
		t.Fatalf("ReadJSONL legacy: %v", err)
	}
	if legHdr.Model != "gpt-5.4" || legHdr.ModelAlias != "" {
		t.Errorf("legacy header = (%q, %q)", legHdr.Model, legHdr.ModelAlias)
	}
	var canonBuf bytes.Buffer
	if err := session.WriteJSONL(&canonBuf, legHdr, nil); err != nil {
		t.Fatalf("WriteJSONL legacy: %v", err)
	}
	if strings.Contains(canonBuf.String(), `"modelAlias"`) {
		t.Errorf("canonical header should omit modelAlias: %s", canonBuf.String())
	}
}

func entryIDs(es []session.Entry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.ID
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
