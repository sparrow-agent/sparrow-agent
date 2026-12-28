package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSemanticFlagsMutualExclusion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	var out, errOut bytes.Buffer
	code := dispatch(context.Background(), cliOptions{semanticFlag: true, noSemanticFlag: true, prompt: "hi"}, &out, &errOut)
	if code != 2 || !strings.Contains(errOut.String(), "--semantic and --no-semantic") {
		t.Fatalf("expected exit 2 mutual exclusion, got code=%d stderr=%q", code, errOut.String())
	}
}

func TestDoctorSemanticGoplsMissingIsNonFatalWarning(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(p, []byte("[semantic]\nenabled = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir()) // gopls absent
	var out bytes.Buffer
	code := doctor(p, false, &out)
	if code != 0 {
		t.Fatalf("doctor with missing gopls should stay exit 0 (warning only), got %d: %s", code, out.String())
	}
	if !strings.Contains(out.String(), "gopls not found") {
		t.Fatalf("expected gopls warning text, got %q", out.String())
	}
}
