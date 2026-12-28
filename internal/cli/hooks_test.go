package cli

import (
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

func TestHookModelSettingsFromLiveTracksSwitches(t *testing.T) {
	live := &LiveConfig{Model: "m1", ProviderName: "p1", ContextWindow: 64000}
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride("p2", "key-p2")
	fn := HookModelSettingsFromLive(live, creds, nil, "/tmp/work")
	first := fn()
	if first.Model != "m1" || first.ProviderName != "p1" || first.ContextWindow != 64000 {
		t.Fatalf("initial settings = %+v", first)
	}
	live.Model = "m2"
	live.ProviderName = "p2"
	live.ActiveModelEntry = &pubconfig.ModelEntry{MaxOutputTokens: 1024, ServiceTier: "priority"}
	second := fn()
	if second.Model != "m2" || second.ProviderName != "p2" || second.MaxOutputTokens != 1024 || second.ServiceTier != "priority" {
		t.Fatalf("updated settings = %+v", second)
	}
	if key := second.GetAPIKey(t.Context(), "p2"); key != "key-p2" {
		t.Fatalf("credential lookup = %q", key)
	}
}
