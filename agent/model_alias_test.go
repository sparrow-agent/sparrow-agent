package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func assertAliasSettings(t *testing.T, s *Session, wantProv, wantModel, wantAlias, wantBaseURL string, wantWindow int, wantTemp float64, wantMaxCtx, wantReserve, wantMaxWidth int) {
	t.Helper()
	if s.Provider() != wantProv || s.Model() != wantModel || s.modelAlias != wantAlias {
		t.Fatalf("identity = (prov=%q, model=%q, alias=%q), want (%q, %q, %q)",
			s.Provider(), s.Model(), s.modelAlias, wantProv, wantModel, wantAlias)
	}
	if s.baseURL != wantBaseURL {
		t.Fatalf("baseURL = %q, want %q", s.baseURL, wantBaseURL)
	}
	if s.runCfg.ContextWindow != wantWindow {
		t.Fatalf("ContextWindow = %d, want %d", s.runCfg.ContextWindow, wantWindow)
	}
	if s.runCfg.Temperature == nil || *s.runCfg.Temperature != wantTemp {
		t.Fatalf("Temperature = %v, want %v", s.runCfg.Temperature, wantTemp)
	}
	if s.runCfg.Compaction.MaxContext != wantMaxCtx || s.runCfg.Compaction.ReserveTokens != wantReserve {
		t.Fatalf("Compaction = (%d, %d), want (%d, %d)",
			s.runCfg.Compaction.MaxContext, s.runCfg.Compaction.ReserveTokens, wantMaxCtx, wantReserve)
	}
	if s.activeImageLimits == nil || s.activeImageLimits.MaxWidthPx != wantMaxWidth {
		t.Fatalf("ImageLimits = %+v, want MaxWidthPx=%d", s.activeImageLimits, wantMaxWidth)
	}
}

func TestModelAlias_WithModelConfigPersistsAndResumes(t *testing.T) {
	dir := t.TempDir()
	store, err := session.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	entry := config.ModelEntry{
		ID:            "anthropic",
		BaseURL:       "https://alias-gw.example/v1",
		ContextWindow: config.IntVal(111_000),
		SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
			"off": {Temperature: f64(0.3)},
		},
		Compaction: &config.CompactionBudget{
			MaxContext: config.IntVal(66_000),
			Reserved:   config.IntVal(6_000),
		},
		ImageLimits: &config.ImageInputLimits{MaxWidthPx: 480},
	}

	sess, err := New(
		WithModel("anthropic"),
		WithModelConfig(entry),
		WithThinkingLevel("off"),
		WithAPIKey("sk-ant-test"),
		WithSessionStore(store),
		WithSessionID("alias-explicit"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	assertAliasSettings(t, sess, "anthropic", "claude-fable-5-2", "anthropic", "https://alias-gw.example/v1", 111_000, 0.3, 66_000, 6_000, 480)
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}

	tr, err := store.Get("alias-explicit")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Header.Model != "claude-fable-5-2" || tr.Header.ModelAlias != "anthropic" {
		t.Fatalf("header = (model=%q, alias=%q), want (claude-fable-5-2, anthropic)", tr.Header.Model, tr.Header.ModelAlias)
	}

	resumed, err := Resume(context.Background(), store, "alias-explicit",
		WithModelConfig(entry),
		WithAPIKey("sk-ant-test"),
	)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer resumed.Close()
	assertAliasSettings(t, resumed, "anthropic", "claude-fable-5-2", "anthropic", "https://alias-gw.example/v1", 111_000, 0.3, 66_000, 6_000, 480)
}

func TestModelAlias_WithConfigBareAndPrefixedAliasesSurviveResumeAndSwitchLeaf(t *testing.T) {
	dir := t.TempDir()
	store, err := session.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	appCfg := config.Config{
		Model:  "anthropic",
		APIKey: "sk-alias-key",
		Models: []config.ModelEntry{
			{
				ID:            "anthropic",
				BaseURL:       "https://ant-alias.example/v1",
				ContextWindow: config.IntVal(115_000),
				SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
					"off": {Temperature: f64(0.25)},
				},
				Compaction: &config.CompactionBudget{
					MaxContext: config.IntVal(70_000),
					Reserved:   config.IntVal(7_000),
				},
				ImageLimits: &config.ImageInputLimits{MaxWidthPx: 320},
			},
			{
				ID:            "minimax-cn/custom-m",
				BaseURL:       "https://mm-alias.example/v1",
				ContextWindow: config.IntVal(125_000),
				SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
					"off": {Temperature: f64(0.4)},
				},
				Compaction: &config.CompactionBudget{
					MaxContext: config.IntVal(80_000),
					Reserved:   config.IntVal(8_000),
				},
				ImageLimits: &config.ImageInputLimits{MaxWidthPx: 640},
			},
		},
	}

	// Pass nil catalog so config.NewCatalog seeds built-in presets (including claude-fable-5-2).
	// The user alias entry "anthropic" must NOT be shadowed by the built-in preset.
	sess, err := New(
		WithConfig(appCfg, nil),
		WithThinkingLevel("off"),
		WithSessionStore(store),
		WithSessionID("alias-cfg"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	assertAliasSettings(t, sess, "anthropic", "claude-fable-5-2", "anthropic", "https://ant-alias.example/v1", 115_000, 0.25, 70_000, 7_000, 320)

	// Switch to canonical ID of the same wire model: must clear alias and revert to built-in preset settings.
	if err := sess.SetModel("claude-fable-5-2"); err != nil {
		t.Fatalf("SetModel(claude-fable-5-2): %v", err)
	}
	canonLeaf := sess.LeafID()
	if sess.modelAlias != "" || sess.baseURL != "" || sess.runCfg.ContextWindow != 200_000 {
		t.Fatalf("after SetModel(canonical): alias=%q baseURL=%q window=%d", sess.modelAlias, sess.baseURL, sess.runCfg.ContextWindow)
	}

	// Switch to <provider>/<model> alias with BaseURL only (no Provider, no Protocol).
	if err := sess.SetModel("minimax-cn/custom-m"); err != nil {
		t.Fatalf("SetModel(minimax-cn/custom-m): %v", err)
	}
	mmLeaf := sess.LeafID()
	assertAliasSettings(t, sess, "minimax-cn", "custom-m", "minimax-cn/custom-m", "https://mm-alias.example/v1", 125_000, 0.4, 80_000, 8_000, 640)
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}

	// Resume without WithModel must keep minimax-cn provider (not OpenRouter) and all alias settings.
	resumed, err := Resume(context.Background(), store, "alias-cfg", WithConfig(appCfg, nil))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer resumed.Close()
	assertAliasSettings(t, resumed, "minimax-cn", "custom-m", "minimax-cn/custom-m", "https://mm-alias.example/v1", 125_000, 0.4, 80_000, 8_000, 640)

	// SwitchLeaf back to canonical leaf clears alias.
	if err := resumed.SwitchLeaf(context.Background(), canonLeaf); err != nil {
		t.Fatalf("SwitchLeaf(canon): %v", err)
	}
	if resumed.modelAlias != "" || resumed.baseURL != "" || resumed.runCfg.ContextWindow != 200_000 {
		t.Fatalf("after SwitchLeaf(canon): alias=%q baseURL=%q window=%d", resumed.modelAlias, resumed.baseURL, resumed.runCfg.ContextWindow)
	}

	// SwitchLeaf back to minimax-cn alias branch restores provider, custom BaseURL, and settings.
	if err := resumed.SwitchLeaf(context.Background(), mmLeaf); err != nil {
		t.Fatalf("SwitchLeaf(mm): %v", err)
	}
	assertAliasSettings(t, resumed, "minimax-cn", "custom-m", "minimax-cn/custom-m", "https://mm-alias.example/v1", 125_000, 0.4, 80_000, 8_000, 640)

	// Reset restores root header alias ("anthropic") and all settings.
	resumed.Reset()
	assertAliasSettings(t, resumed, "anthropic", "claude-fable-5-2", "anthropic", "https://ant-alias.example/v1", 115_000, 0.25, 70_000, 7_000, 320)
}

func TestModelAlias_InMemoryResetAndMissingCwdForkAndCanonicalOmitsField(t *testing.T) {
	appCfg := config.Config{
		Model:  "anthropic",
		APIKey: "sk-mem-key",
		Models: []config.ModelEntry{
			{
				ID:            "anthropic",
				BaseURL:       "https://mem-alias.example/v1",
				ContextWindow: config.IntVal(112_000),
				SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
					"off": {Temperature: f64(0.15)},
				},
				Compaction: &config.CompactionBudget{
					MaxContext: config.IntVal(55_000),
					Reserved:   config.IntVal(5_000),
				},
				ImageLimits: &config.ImageInputLimits{MaxWidthPx: 256},
			},
		},
	}

	// In-memory Reset preserves initial alias settings.
	memSess, err := New(WithConfig(appCfg, nil), WithThinkingLevel("off"))
	if err != nil {
		t.Fatalf("New in-memory: %v", err)
	}
	defer memSess.Close()
	if err := memSess.SetModel("claude-fable-5-2"); err != nil {
		t.Fatalf("SetModel canonical: %v", err)
	}
	if memSess.modelAlias != "" || memSess.baseURL != "" {
		t.Fatalf("expected alias cleared after canonical SetModel, got alias=%q baseURL=%q", memSess.modelAlias, memSess.baseURL)
	}
	memSess.Reset()
	assertAliasSettings(t, memSess, "anthropic", "claude-fable-5-2", "anthropic", "https://mem-alias.example/v1", 112_000, 0.15, 55_000, 5_000, 256)

	// MissingCwdFork preserves ModelAlias into the forked session and across a second Resume.
	storeDir := t.TempDir()
	store, err := session.NewFileStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	oldCwd := filepath.Join(t.TempDir(), "gone")
	if err := os.MkdirAll(oldCwd, 0o755); err != nil {
		t.Fatal(err)
	}
	persisted, err := New(
		WithConfig(appCfg, nil),
		WithThinkingLevel("off"),
		WithWorkingDir(oldCwd),
		WithSessionStore(store),
		WithSessionID("fork-alias"),
	)
	if err != nil {
		t.Fatalf("New persisted: %v", err)
	}
	if err := persisted.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(oldCwd); err != nil {
		t.Fatal(err)
	}

	newCwd := t.TempDir()
	forked, err := Resume(context.Background(), store, "fork-alias",
		WithConfig(appCfg, nil),
		WithWorkingDir(newCwd),
		WithMissingCwdPolicy(session.MissingCwdFork),
	)
	if err != nil {
		t.Fatalf("Resume fork: %v", err)
	}
	forkID := forked.ID()
	assertAliasSettings(t, forked, "anthropic", "claude-fable-5-2", "anthropic", "https://mem-alias.example/v1", 112_000, 0.15, 55_000, 5_000, 256)
	if err := forked.Close(); err != nil {
		t.Fatal(err)
	}

	resumedFork, err := Resume(context.Background(), store, forkID, WithConfig(appCfg, nil))
	if err != nil {
		t.Fatalf("Resume forked session: %v", err)
	}
	defer resumedFork.Close()
	assertAliasSettings(t, resumedFork, "anthropic", "claude-fable-5-2", "anthropic", "https://mem-alias.example/v1", 112_000, 0.15, 55_000, 5_000, 256)

	// Canonical model writes no modelAlias field to disk.
	canonSess, err := New(
		WithModel("claude-fable-5-2"),
		WithAPIKey("sk-canon"),
		WithSessionStore(store),
		WithSessionID("canon-no-alias"),
	)
	if err != nil {
		t.Fatalf("New canonical: %v", err)
	}
	if err := canonSess.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(storeDir, session.FileName("canon-no-alias")))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"modelAlias"`) {
		t.Fatalf("canonical session JSONL should omit modelAlias: %s", string(raw))
	}
}
