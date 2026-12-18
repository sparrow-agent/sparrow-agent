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
		WithThinkingLevel("low"),
		WithoutTools(),
		WithWorkingDir(t.TempDir()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sess.Close()
	origProvName := sess.Provider()
	origModel := sess.Model()
	origThinking := sess.runCfg.ThinkingLevel
	origWindow := sess.runCfg.ContextWindow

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

	// Now test same-provider model switch (anthropic: claude-opus-4-8 -> claude-sonnet-4-6) updates Model + ContextWindow.
	if _, err := store.Append(sess.ID(),
		session.Entry{
			ID:        "e-mc-same",
			ParentID:  "e-root",
			Timestamp: now.Add(3 * time.Second),
			Type:      session.EntryTypeModelChange,
			ModelChange: &session.ModelChangeData{
				Provider: "openai",
				Model:    "gpt-5.4",
			},
		},
		session.Entry{
			ID:        "e-mc-same-2",
			ParentID:  "e-mc-same",
			Timestamp: now.Add(4 * time.Second),
			Type:      session.EntryTypeModelChange,
			ModelChange: &session.ModelChangeData{
				Provider: "openai",
				Model:    "o3",
			},
		},
	); err != nil {
		t.Fatal(err)
	}

	if err := sess.SwitchLeaf(context.Background(), "e-mc-same"); err != nil {
		t.Fatalf("SwitchLeaf same-branch 1: %v", err)
	}
	if sess.Model() != "gpt-5.4" || sess.runCfg.Model != "gpt-5.4" {
		t.Fatalf("after switch to gpt-5.4: Model=%q runCfg.Model=%q", sess.Model(), sess.runCfg.Model)
	}
	if err := sess.SwitchLeaf(context.Background(), "e-mc-same-2"); err != nil {
		t.Fatalf("SwitchLeaf same-provider model_change: %v", err)
	}
	if sess.Model() != "o3" || sess.runCfg.Model != "o3" {
		t.Fatalf("same-provider SwitchLeaf ignored model_change: Model=%q runCfg.Model=%q", sess.Model(), sess.runCfg.Model)
	}

	// Switch back to e-tc (anthropic / claude-opus-4-8 / high), then SwitchLeaf to "" (empty root)
	// must restore Header's original provider, model, thinking level, context window, and base provider instance.
	if err := sess.SwitchLeaf(context.Background(), "e-tc"); err != nil {
		t.Fatalf("SwitchLeaf(e-tc): %v", err)
	}
	if err := sess.SwitchLeaf(context.Background(), ""); err != nil {
		t.Fatalf("SwitchLeaf empty root: %v", err)
	}
	if sess.LeafID() != "" || len(sess.agentCtx.Messages) != 0 {
		t.Errorf("empty root state: leaf=%q msgs=%d", sess.LeafID(), len(sess.agentCtx.Messages))
	}
	if sess.Provider() != origProvName || sess.runCfg.Provider != origProvName {
		t.Errorf("provider after SwitchLeaf(\"\") = %q/%q, want %q", sess.Provider(), sess.runCfg.Provider, origProvName)
	}
	if sess.Model() != origModel || sess.runCfg.Model != origModel {
		t.Errorf("model after SwitchLeaf(\"\") = %q/%q, want %q", sess.Model(), sess.runCfg.Model, origModel)
	}
	if sess.runCfg.ThinkingLevel != origThinking {
		t.Errorf("ThinkingLevel after SwitchLeaf(\"\") = %q, want %q", sess.runCfg.ThinkingLevel, origThinking)
	}
	if sess.runCfg.ContextWindow != origWindow {
		t.Errorf("ContextWindow after SwitchLeaf(\"\") = %d, want %d", sess.runCfg.ContextWindow, origWindow)
	}
	if sess.env.Provider != origProvider {
		t.Errorf("SwitchLeaf(\"\") did not restore original custom base provider instance")
	}

	// Switch to e-tc again, then Reset() must likewise reset runtime model/provider/thinking/contextWindow.
	if err := sess.SwitchLeaf(context.Background(), "e-tc"); err != nil {
		t.Fatalf("SwitchLeaf(e-tc) before Reset: %v", err)
	}
	if sess.Model() != "claude-opus-4-8" || sess.runCfg.ThinkingLevel != "high" {
		t.Fatalf("pre-Reset setup failed: model=%q thinking=%q", sess.Model(), sess.runCfg.ThinkingLevel)
	}
	sess.Reset()
	if sess.LeafID() != "" || len(sess.agentCtx.Messages) != 0 {
		t.Errorf("Reset state: leaf=%q msgs=%d", sess.LeafID(), len(sess.agentCtx.Messages))
	}
	if sess.Provider() != origProvName || sess.Model() != origModel || sess.runCfg.ThinkingLevel != origThinking || sess.runCfg.ContextWindow != origWindow {
		t.Errorf("Reset did not restore header config: provider=%q model=%q thinking=%q window=%d",
			sess.Provider(), sess.Model(), sess.runCfg.ThinkingLevel, sess.runCfg.ContextWindow)
	}
	if sess.runCfg.Model != origModel || sess.runCfg.Provider != origProvName || sess.env.Provider != origProvider {
		t.Errorf("Reset did not restore runCfg/env provider: runCfg=%q/%q", sess.runCfg.Provider, sess.runCfg.Model)
	}

	// Even if store.Get fails during Reset (e.g. session removed on disk), Reset falls back to base config.
	if err := sess.SwitchLeaf(context.Background(), "e-tc"); err != nil {
		t.Fatalf("SwitchLeaf(e-tc) before store-failure Reset: %v", err)
	}
	if err := store.Delete(sess.ID()); err != nil {
		t.Fatal(err)
	}
	sess.Reset()
	if sess.Provider() != origProvName || sess.Model() != origModel || sess.runCfg.ThinkingLevel != origThinking || sess.runCfg.ContextWindow != origWindow {
		t.Errorf("Reset fallback on store error failed: provider=%q model=%q thinking=%q window=%d",
			sess.Provider(), sess.Model(), sess.runCfg.ThinkingLevel, sess.runCfg.ContextWindow)
	}
}
