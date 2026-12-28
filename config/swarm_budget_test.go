package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSwarmBudgetConfigDecodeAndValidate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte("[swarm]\nmax_workers = 3\ndefault_model = \"fast\"\nmax_tokens = 50000\nmax_cost_usd = 2.5\n[swarm.models]\nfast = \"provider/model-a\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := NewStore(p).Load()
	if err != nil || len(res.Diagnostics) != 0 {
		t.Fatalf("Load diags=%+v err=%v", res.Diagnostics, err)
	}
	sw := res.Config.Swarm
	if sw.MaxWorkers != 3 || sw.MaxTokens != 50000 || sw.MaxCostUSD != 2.5 || sw.DefaultModel != "fast" {
		t.Fatalf("unexpected swarm settings: %+v", sw)
	}
	for _, bad := range []SwarmSettings{{MaxTokens: -1}, {MaxCostUSD: -0.1}} {
		diags := Validate(Config{Swarm: bad})
		if len(diags) == 0 {
			t.Fatalf("expected Validate error for %+v", bad)
		}
	}
}
