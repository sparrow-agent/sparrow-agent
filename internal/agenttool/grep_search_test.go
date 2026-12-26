package agenttool

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestGrepBackendParity(t *testing.T) {
	rg, err := exec.LookPath("rg")
	if err != nil {
		t.Skip("rg not installed")
	}
	dir, extra, outside := seedTree(t), seedTree(t), seedTree(t)
	tool := &GrepTool{Root: dir, ExtraRoots: []string{extra}}
	if err := os.WriteFile(filepath.Join(dir, ".hidden.go"), []byte("hello\x00\r\nhello 5\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(filepath.Join(outside, "main.go"), filepath.Join(dir, "escape.go"))
	if err := os.WriteFile(filepath.Join(dir, "limit.txt"), []byte(strings.Repeat("many\n", 1100)), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ pattern, path, glob, want string }{
		{"hello", "", "*.go", "5 match(es)"}, {"hello", extra, "*.go", "3 match(es)"}, {"hello", outside, "", "outside"},
		{"many", "", "", "truncated at 1000"}, {"hello [0-9]$", "", "", "1 match(es)"}, {"(?i)HELLO", "", "*.go", "5 match(es)"},
	} {
		args := map[string]any{"pattern": tc.pattern, "path": tc.path, "glob": tc.glob}
		t.Setenv("PATH", filepath.Dir(rg))
		a := resultText(runSearch(t, tool, args))
		t.Setenv("PATH", t.TempDir())
		b := resultText(runSearch(t, tool, args))
		if a != b || !strings.Contains(a, tc.want) || strings.Contains(a, "escape.go") {
			t.Fatalf("%v got %.200q / %.200q", args, a, b)
		}
		for _, path := range []string{filepath.Dir(rg), ""} {
			t.Setenv("PATH", path)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			res, _ := tool.Execute(ctx, "cancel", []byte(`{"pattern":"hello"}`), nil)
			if !strings.Contains(resultText(res), "canceled") {
				t.Fatal(res)
			}
		}
	}
}

func TestGrepCandidatesAndFallback(t *testing.T) {
	dir := seedTree(t)
	var matches []string
	s := newGrepSearch(t.Context(), regexp.MustCompile("hello"), &matches)
	for _, name := range []string{"main.go", ".gitignore"} {
		if err := s.add(filepath.Join(dir, name), name); err != nil {
			t.Fatal(err)
		}
	}
	if s.rg != "" {
		hits := s.candidates()
		if !hits[filepath.Join(dir, "main.go")] || hits[filepath.Join(dir, ".gitignore")] {
			t.Fatal(hits)
		}
		s.rg = filepath.Join(dir, "missing")
	}
	if err := s.flush(); err != nil || len(matches) != 1 {
		t.Fatal(err, matches)
	}
}

func TestGrepDoesNotPassSecrets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := seedTree(t)
	t.Setenv("SPARROW_PRIVATE", "secret")
	t.Setenv("FUTURE_API_KEY", "secret")
	rg := filepath.Join(dir, "rg")
	if err := os.WriteFile(rg, []byte(`#!/bin/sh
if [ -n "$SPARROW_PRIVATE$FUTURE_API_KEY" ]; then exit 2; fi
exit 1
`), 0700); err != nil {
		t.Fatal(err)
	}
	var matches []string
	s := newGrepSearch(t.Context(), regexp.MustCompile("hello"), &matches)
	s.rg = rg
	if err := s.add(filepath.Join(dir, "main.go"), "main.go"); err != nil {
		t.Fatal(err)
	}
	if s.candidates() == nil {
		t.Fatal("rg inherited credentials or failed")
	}
}
