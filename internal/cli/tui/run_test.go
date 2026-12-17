package tui

import (
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

// TestResumeHint verifies the exit hint is emitted only for a persisted session
// with an id, and uses the --resume flag form the CLI accepts.
func TestResumeHint(t *testing.T) {
	cases := []struct {
		name string
		res  RunResult
		want string
	}{
		{
			name: "resumable",
			res:  RunResult{SessionID: "abc-123", Resumable: true},
			want: "\nTo resume this session:\nsparrow --resume abc-123\n",
		},
		{
			name: "not persisted",
			res:  RunResult{SessionID: "abc-123", Resumable: false},
			want: "",
		},
		{
			name: "missing id",
			res:  RunResult{SessionID: "", Resumable: true},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.res.ResumeHint(); got != tc.want {
				t.Errorf("ResumeHint() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestResumableReflectsPersistence verifies a fresh session is not advertised as
// resumable until its first turn persists, while a resumed session is.
func TestResumableReflectsPersistence(t *testing.T) {
	store := newTestStore(t)
	s, _, err := newRunSessionWithStore(store, Options{Model: "m", ProviderName: "p"})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	if s.resumable() {
		t.Error("fresh session should not be resumable before its first persist")
	}

	s.agentCtx.Messages = append(s.agentCtx.Messages,
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}},
	)
	if err := s.persist(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	if !s.resumable() {
		t.Error("session should be resumable after persist")
	}
	if got := (RunResult{SessionID: s.header.ID, Resumable: s.resumable()}).ResumeHint(); got == "" {
		t.Error("persisted session should produce a resume hint")
	}

	resumed, _, err := newRunSessionWithStore(store, Options{ResumeID: s.header.ID})
	if err != nil {
		t.Fatalf("newRunSessionWithStore resume: %v", err)
	}
	if !resumed.resumable() {
		t.Error("resumed session should be resumable")
	}

	// A header-only session file (e.g. from /fork before the first message) has
	// persisted == 0 but is still loadable via --resume.
	emptyID := saveSession(t, store, nil)
	emptyResumed, _, err := newRunSessionWithStore(store, Options{ResumeID: emptyID})
	if err != nil {
		t.Fatalf("newRunSessionWithStore resume empty: %v", err)
	}
	if !emptyResumed.resumable() {
		t.Error("header-only session should be resumable")
	}
}
