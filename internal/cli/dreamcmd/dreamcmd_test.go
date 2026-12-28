package dreamcmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/dream"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

func TestIsStatusCommandAndHasDryRun(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{"/dream status", true},
		{"/dream  status ", true},
		{"/dream STATUS", true},
		{"/dream status --extra", false},
		{"/dream", false},
		{"/dreamer status", false},
	}
	for _, tc := range cases {
		if got := IsStatusCommand(tc.line); got != tc.want {
			t.Errorf("IsStatusCommand(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
	if !HasDryRun("/dream --dry-run") || HasDryRun("/dream --dryrun") || HasDryRun("/dream status") {
		t.Fatal("HasDryRun standalone flag matching broken")
	}
}

func TestLockHeldUsesFlockWithoutCreatingFiles(t *testing.T) {
	root := t.TempDir()
	lockFile := filepath.Join(root, "global", "dream", "dream.lock")
	if LockHeld(root) {
		t.Fatal("LockHeld = true on empty root")
	}
	if _, err := os.Stat(lockFile); !os.IsNotExist(err) {
		t.Fatalf("LockHeld created lock file on empty root: %v", err)
	}

	lk, err := dream.AcquireLock(root)
	if err != nil {
		t.Fatal(err)
	}
	if !LockHeld(root) {
		t.Fatal("LockHeld = false while flock is held")
	}
	var buf bytes.Buffer
	RenderStatus(&buf, root, dream.Config{}, time.Now())
	if !strings.Contains(buf.String(), "yes (lock held)") {
		t.Fatalf("RenderStatus missing lock state:\n%s", buf.String())
	}

	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	if LockHeld(root) {
		t.Fatal("LockHeld = true after lock released")
	}
	buf.Reset()
	RenderStatus(&buf, root, dream.Config{}, time.Now())
	if strings.Contains(buf.String(), "yes (lock held)") {
		t.Fatalf("RenderStatus still shows held lock:\n%s", buf.String())
	}
}

func TestRenderStatusModelStateAndReport(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	enabled := false
	cfg := dream.NewConfig(&enabled, 7, 20).WithModel("  gateway/model-x  ")
	rep := dream.Report{Merged: 2, Deduped: 1, Notes: []string{"note-a"}}
	st := dream.State{LastRunAt: now.Add(-time.Hour), LastStatus: "ok", LastReport: &rep}
	if err := dream.SaveState(root, st); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	RenderStatus(&buf, root, cfg, now)
	out := buf.String()
	for _, want := range []string{"disabled", "gateway/model-x", "model:", "note-a", "merged 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("RenderStatus output missing %q:\n%s", want, out)
		}
	}
}

func TestRenderStatusShowsFailureAndCooldown(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	lastRun := now.Add(-30 * 24 * time.Hour)
	st := dream.State{LastRunAt: lastRun, LastStatus: "failed", LastFailure: now.Add(-10 * time.Minute)}
	if err := dream.SaveState(root, st); err != nil {
		t.Fatal(err)
	}
	enabled := true
	cfg := dream.NewConfig(&enabled, 7, 20)
	var buf bytes.Buffer
	RenderStatus(&buf, root, cfg, now)
	out := buf.String()
	if !strings.Contains(out, "last failure:") {
		t.Fatalf("expected last failure line:\n%s", out)
	}
	if !strings.Contains(out, "failure cooldown") {
		t.Fatalf("expected failure cooldown in next due:\n%s", out)
	}
}

func TestFormatNextDueCooldownOnlyWhenDelaying(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	enabled := true
	cfg := dream.NewConfig(&enabled, 7, 20)
	lastFailure := now.Add(-10 * time.Minute)

	futureNormalDue := dream.State{LastRunAt: now.Add(-time.Hour), LastStatus: "failed", LastFailure: lastFailure}
	if got := formatNextDue(cfg, futureNormalDue, now); strings.Contains(got, "failure cooldown") || !strings.HasPrefix(got, "in 6d 23h") {
		t.Fatalf("normal due later than cooldown should win, got %q", got)
	}

	neverRun := dream.State{LastStatus: "failed", LastFailure: lastFailure}
	if got := formatNextDue(cfg, neverRun, now); got != "manual first run required" {
		t.Fatalf("never-run failure cooldown should still require manual first run, got %q", got)
	}

	overdue := dream.State{LastRunAt: now.Add(-30 * 24 * time.Hour), LastStatus: "failed", LastFailure: lastFailure}
	if got := formatNextDue(cfg, overdue, now); got != "in 50m (failure cooldown)" {
		t.Fatalf("overdue run delayed by cooldown should show remaining cooldown, got %q", got)
	}
}

func TestParentModelEnvRoundTripAndDedup(t *testing.T) {
	pm := &ParentModel{
		Model: "live-model", BaseURL: "https://live.example/v1", Protocol: "openai",
		Provider: "openai", APIKey: "sk-live-secret", APIKeySource: "cli --api-key",
		ActiveCredential: "", ThinkingLevel: "high",
		DefaultBaseURL: "https://default.example/v1", DefaultProtocol: "openai", EntryScoped: true,
	}
	base := []string{"PATH=/usr/bin", "SPARROW_DREAM_PARENT_MODEL=stale", "HOME=/tmp"}
	env := appendParentEnv(base, pm)
	count := 0
	kv := map[string]string{}
	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		if strings.HasPrefix(k, "SPARROW_DREAM_PARENT_") {
			count++
			if strings.Contains(v, "sk-live-secret") && k != envParentAPIKey {
				t.Fatalf("API key leaked into non-key var %s", k)
			}
		}
		kv[k] = v
	}
	if count != 11 {
		t.Fatalf("expected 11 parent env vars without stale duplicates, got %d: %v", count, env)
	}
	got := ParentModelFromEnv(func(k string) string { return kv[k] })
	if got == nil || *got != *pm {
		t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", got, *pm)
	}
	for _, args := range [][]string{{"--dream"}, {"--dream", "--dream-dry-run", "-C", "/proj"}} {
		for _, a := range args {
			if strings.Contains(a, pm.APIKey) {
				t.Fatal("API key must not appear in argv")
			}
		}
	}
	if ParentModelFromEnv(func(string) string { return "" }) != nil {
		t.Fatal("empty env should yield nil ParentModel")
	}
}

func TestNewParentModelCredentialSources(t *testing.T) {
	live := &cli.LiveConfig{Model: "m1", ProviderName: "openai", BaseURL: "https://a.example/v1", Protocol: "openai", ThinkingLevel: agentcore.ThinkingHigh, ActiveCredential: "entry-key"}
	creds := provider.NewCredentialStore(nil)
	creds.SetActiveOverride("openai", "sk-entry-active", "config credential \"entry-key\"")
	pm := NewParentModel(context.Background(), live, creds)
	if pm == nil || pm.APIKey != "sk-entry-active" || pm.ActiveCredential != "entry-key" || pm.APIKeySource == "cli --api-key" {
		t.Fatalf("active entry credential source wrong: %+v", pm)
	}

	live.ActiveCredential = ""
	creds = provider.NewCredentialStore(nil)
	creds.SetOverrideWithSource("openai", "sk-cli", "cli --api-key")
	pm = NewParentModel(context.Background(), live, creds)
	if pm.APIKey != "sk-cli" || pm.APIKeySource != "cli --api-key" {
		t.Fatalf("cli --api-key source should be preserved: %+v", pm)
	}
}

func TestNewParentModelScopedCLIKeyPreserved(t *testing.T) {
	live := &cli.LiveConfig{Model: "m1", ProviderName: "openai", BaseURL: "https://conn.example/v1", Protocol: "openai", ActiveCredential: "conn-model"}
	creds := provider.NewCredentialStore(nil)
	creds.SetActiveOverride("openai", "sk-scoped-cli", "cli --api-key")
	pm := NewParentModel(context.Background(), live, creds)
	if pm.APIKey != "sk-scoped-cli" || pm.APIKeySource != "cli --api-key" || pm.ActiveCredential != "" {
		t.Fatalf("scoped CLI key must be carried as global cli --api-key override: %+v", pm)
	}
}
