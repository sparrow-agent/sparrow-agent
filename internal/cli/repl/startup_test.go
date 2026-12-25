package repl

import (
	"bufio"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartupProjectTemplates(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	cwd := t.TempDir()
	dir := filepath.Join(cwd, ".sparrow", "prompts")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "projectlocal.md"), []byte("template"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		input         string
		approve, want bool
	}{{"", true, true}, {"2\n", false, true}, {"1\n1\n", false, true}, {"3\n1\n", false, false}} {
		mgr, err := trust.NewManager("")
		if err != nil {
			t.Fatal(err)
		}
		reg, err := startupRegistry(io.Discard, bufio.NewReader(strings.NewReader(tc.input)), mgr, cwd, Options{Approve: tc.approve}, &cli.LiveConfig{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := reg.Lookup("projectlocal"); ok != tc.want {
			t.Fatal(tc)
		}
	}
}
