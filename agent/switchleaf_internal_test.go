package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/session"
)

func TestSwitchLeafRebuildsProviderStreamAndContextWindow(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-or-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-ant-key")
	t.Setenv("SPARROW_HOME", t.TempDir())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	store := session.NewMemoryStore()
	sess, err := New(
		WithSessionStore(store),
		WithModel("openrouter/free"),
		WithBaseURL(srv.URL),
		WithProtocol("openai"),
		WithoutTools(),
		WithWorkingDir(t.TempDir()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sess.Close()

	now := time.Now().UTC()
	appended, err := store.Append(sess.ID(),
		session.Entry{
			ID:        "e-root",
			Timestamp: now,
			Type:      session.EntryTypeMessage,
			Message:   &session.Message{Role: session.RoleUser, Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "hi"}}},
		},
		session.Entry{
			ID:        "e-mc",
			ParentID:  "e-root",
			Timestamp: now.Add(time.Second),
			Type:      session.EntryTypeModelChange,
			ModelChange: &session.ModelChangeData{
				Provider: "anthropic",
				Model:    "claude-opus-4-8",
			},
		},
		session.Entry{
			ID:        "e-tc",
			ParentID:  "e-mc",
			Timestamp: now.Add(2 * time.Second),
			Type:      session.EntryTypeThinkingLevelChange,
			ThinkingLevelChange: &session.ThinkingLevelChangeData{
				Level: "high",
			},
		},
	)
	if err != nil || len(appended) != 3 {
		t.Fatalf("Append: err=%v len=%d", err, len(appended))
	}

	origProvider := sess.env.Provider
	if err := sess.SwitchLeaf(context.Background(), "e-tc"); err != nil {
		t.Fatalf("SwitchLeaf: %v", err)
	}

	if sess.Provider() != "anthropic" {
		t.Errorf("Provider() = %q, want anthropic", sess.Provider())
	}
	if sess.Model() != "claude-opus-4-8" {
		t.Errorf("Model() = %q, want claude-opus-4-8", sess.Model())
	}
	if sess.runCfg.Provider != "anthropic" || sess.runCfg.Model != "claude-opus-4-8" {
		t.Errorf("runCfg provider/model = %q/%q, want anthropic/claude-opus-4-8", sess.runCfg.Provider, sess.runCfg.Model)
	}
	if sess.runCfg.ThinkingLevel != "high" {
		t.Errorf("ThinkingLevel = %q, want high", sess.runCfg.ThinkingLevel)
	}
	if sess.env.Provider == origProvider || sess.env.Provider.Name() != "anthropic" {
		t.Errorf("env.Provider was not rebuilt to anthropic (got %q)", sess.env.Provider.Name())
	}
	if sess.runCfg.Stream == nil {
		t.Error("runCfg.Stream should be rebuilt and non-nil")
	}
	if sess.runCfg.ContextWindow <= 0 {
		t.Errorf("ContextWindow = %d, want positive", sess.runCfg.ContextWindow)
	}
}
