package config

import (
	"testing"
	"time"
)

func TestStatusLineConfigDefaultsAndBounds(t *testing.T) {
	var c StatusLineConfig
	if c.Enabled() || c.EffectiveCommand() != "" {
		t.Fatal("zero StatusLineConfig should be disabled")
	}
	c = StatusLineConfig{Type: "other", Command: "echo hi"}
	if c.Enabled() {
		t.Fatal("non-command type must not enable command status line")
	}
	c = StatusLineConfig{Type: " Command ", Command: " echo hi ", RefreshMs: 10, TimeoutMs: 999999}
	if !c.Enabled() || c.EffectiveCommand() != "echo hi" {
		t.Fatal("command type should enable with trimmed command")
	}
	if c.RefreshInterval() != 250*time.Millisecond {
		t.Fatalf("refresh floor = %v", c.RefreshInterval())
	}
	if c.Timeout() != 60*time.Second {
		t.Fatalf("timeout ceiling = %v", c.Timeout())
	}
	if c.RefreshInterval() == 0 || (StatusLineConfig{}).RefreshInterval() != 2*time.Second || (StatusLineConfig{}).Timeout() != 5*time.Second {
		t.Fatal("default refresh/timeout mismatch")
	}
}
