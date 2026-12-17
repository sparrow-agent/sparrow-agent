package tui

import (
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// TestWithSessionRendersSkillWarnings verifies startup skill diagnostics appear
// as a warning block right after the banner and before any replayed history.
func TestWithSessionRendersSkillWarnings(t *testing.T) {
	store := newTestStore(t)
	id := saveSession(t, store, agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("earlier question")}},
	})
	opts := Options{
		Model:        "m",
		ProviderName: "p",
		ResumeID:     id,
		SkillWarnings: []runtime.SkillWarning{
			{Path: "/skills/fetch_k8s_deploy/SKILL.md", Reason: "name contains invalid characters"},
			{Path: "/skills/fetch_k8s_deploy/SKILL.md", Reason: "second reason"},
			{Path: "/skills/simplePub/SKILL.md", Reason: "name contains invalid characters"},
		},
	}
	s, history, err := newRunSessionWithStore(store, opts)
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	m := NewModel(opts).withSession(s, history)
	if len(m.transcript.blocks) != 3 {
		t.Fatalf("transcript blocks = %d, want 3 (banner, warnings, history)", len(m.transcript.blocks))
	}
	if m.transcript.blocks[0].role != roleBanner {
		t.Errorf("blocks[0].role = %v, want banner", m.transcript.blocks[0].role)
	}
	blk := m.transcript.blocks[1]
	if blk.role != roleWarning {
		t.Errorf("blocks[1].role = %v, want warning", blk.role)
	}
	for _, want := range []string{
		"[Skill warnings]",
		"/skills/fetch_k8s_deploy/SKILL.md",
		"name contains invalid characters",
		"second reason",
		"/skills/simplePub/SKILL.md",
	} {
		if !strings.Contains(blk.text, want) {
			t.Errorf("warning block missing %q:\n%s", want, blk.text)
		}
	}
	if m.transcript.blocks[2].role != roleUser {
		t.Errorf("blocks[2].role = %v, want replayed history user block", m.transcript.blocks[2].role)
	}
}

// TestWithSessionNoSkillWarnings verifies no warning block is added when there
// are no diagnostics.
func TestWithSessionNoSkillWarnings(t *testing.T) {
	store := newTestStore(t)
	opts := Options{Model: "m", ProviderName: "p"}
	s, history, err := newRunSessionWithStore(store, opts)
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	m := NewModel(opts).withSession(s, history)
	if len(m.transcript.blocks) != 1 || m.transcript.blocks[0].role != roleBanner {
		t.Fatalf("transcript blocks = %+v, want only the banner", m.transcript.blocks)
	}
}

func TestNewModelWithSessionRendersStartupAndSkillWarnings(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	store := newTestStore(t)
	opts := Options{
		Model:           "m",
		ProviderName:    "p",
		StartupWarnings: []string{"invalid context_window \"50%\" (ignoring top-level context_window)"},
		CliPrompts:      []string{"/nonexistent/prompt/template.md"},
		SkillWarnings: []runtime.SkillWarning{
			{Path: "/skills/bad/SKILL.md", Reason: "name invalid"},
		},
	}
	s, history, err := newRunSessionWithStore(store, opts)
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	m := newModelWithSession(opts, s, history)
	if m.slash != s.slash || m.live != s.live || m.creds != s.creds {
		t.Fatal("newModelWithSession should reuse session slash/live/creds directly")
	}
	if len(m.transcript.blocks) != 3 {
		t.Fatalf("transcript blocks = %d, want 3 (banner, startup warnings, skill warnings)", len(m.transcript.blocks))
	}
	if m.transcript.blocks[1].role != roleWarning || !strings.Contains(m.transcript.blocks[1].text, "[Startup warnings]") {
		t.Fatalf("blocks[1] = %+v, want [Startup warnings]", m.transcript.blocks[1])
	}
	for _, want := range []string{"ignoring top-level context_window", "/nonexistent/prompt/template.md"} {
		if !strings.Contains(m.transcript.blocks[1].text, want) {
			t.Errorf("startup warning block missing %q:\n%s", want, m.transcript.blocks[1].text)
		}
	}
	if m.transcript.blocks[2].role != roleWarning || !strings.Contains(m.transcript.blocks[2].text, "[Skill warnings]") {
		t.Fatalf("blocks[2] = %+v, want [Skill warnings]", m.transcript.blocks[2])
	}
}
