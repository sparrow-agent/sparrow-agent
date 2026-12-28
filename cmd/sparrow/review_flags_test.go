package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
)

func TestReviewFlagAndConfigPrecedence(t *testing.T) {
	tr := true
	cfg := config.FileConfig{Review: pubconfig.ReviewConfig{Enabled: &tr, Level: "thorough"}}

	// Config enables review when flag unchanged.
	opts1 := cliOptions{}
	applyFileConfig(&opts1, cfg, func(string) bool { return false })
	if !opts1.review || opts1.reviewLevel != "thorough" {
		t.Fatalf("expected config review enabled/thorough, got %+v", opts1)
	}

	// Explicit --review=false overrides config enabled=true.
	opts2 := cliOptions{review: false}
	applyFileConfig(&opts2, cfg, func(name string) bool { return name == "review" })
	if opts2.review {
		t.Fatal("--review=false must override [review].enabled=true")
	}

	// --review-level=minimal overrides config level.
	opts3 := cliOptions{review: true, reviewLevel: "minimal"}
	applyFileConfig(&opts3, cfg, func(name string) bool { return name == "review-level" })
	if opts3.reviewLevel != "minimal" {
		t.Fatalf("expected CLI review-level to win, got %q", opts3.reviewLevel)
	}
}

func TestReviewInvalidLevelAndDoctorValidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	var out, errOut bytes.Buffer
	code := dispatch(context.Background(), cliOptions{review: true, reviewLevel: "bogus", prompt: "hi"}, &out, &errOut)
	if code != 2 || !strings.Contains(errOut.String(), "invalid review level") {
		t.Fatalf("invalid review level should exit 2, got code=%d stderr=%q", code, errOut.String())
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(p, []byte("[review]\nenabled = true\nlevel = \"standard\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if c := doctor(p, false, &out); c != 0 {
		t.Fatalf("doctor valid review config returned %d: %s", c, out.String())
	}
	if err := os.WriteFile(p, []byte("[review]\nenabled = true\nlevel = \"deep\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if c := doctor(p, false, &out); c == 0 {
		t.Fatalf("doctor invalid review.level should report error: %s", out.String())
	}
}
