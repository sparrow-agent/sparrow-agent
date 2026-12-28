package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReviewConfigDecodeValidateAndClone(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte("[review]\nenabled = true\nlevel = \"thorough\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := NewStore(p).Load()
	if err != nil || len(res.Diagnostics) != 0 {
		t.Fatalf("Load diags=%+v err=%v", res.Diagnostics, err)
	}
	if !res.Config.Review.IsEnabled() || res.Config.Review.EffectiveLevel() != "thorough" {
		t.Fatalf("unexpected review config: %+v", res.Config.Review)
	}
	cp := cloneConfig(res.Config)
	*cp.Review.Enabled = false
	if !res.Config.Review.IsEnabled() {
		t.Fatal("cloneConfig aliased Review.Enabled pointer")
	}

	if got := (ReviewConfig{}).EffectiveLevel(); got != "standard" {
		t.Fatalf("default level = %q, want standard", got)
	}
	if (ReviewConfig{}).IsEnabled() {
		t.Fatal("default review must be disabled")
	}

	for _, lvl := range []string{"minimal", "standard", "thorough", ""} {
		if diags := Validate(Config{Review: ReviewConfig{Level: lvl}}); len(diags) != 0 {
			t.Fatalf("level %q should be valid, got %+v", lvl, diags)
		}
	}
	diags := Validate(Config{Review: ReviewConfig{Level: "bogus"}})
	found := false
	for _, d := range diags {
		if d.Field == "review.level" && d.Severity == SeverityError {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected review.level error diagnostic, got %+v", diags)
	}
}
