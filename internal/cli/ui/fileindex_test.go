package ui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestListWorkspaceFilesNonGitAndGitignore(t *testing.T) {
	dir := t.TempDir()
	for _, rel := range []string{
		"README.md",
		"cmd/app/main.go",
		"node_modules/pkg/index.js",
		"ignored.log",
		"ignored_dir/secret.txt",
	} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*.log\nignored_dir/\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	entries, err := ListWorkspaceFiles(context.Background(), dir, 0)
	if err != nil {
		t.Fatalf("ListWorkspaceFiles: %v", err)
	}

	seen := make(map[string]FileEntry)
	for _, e := range entries {
		seen[e.Path] = e
	}

	if e, ok := seen["README.md"]; !ok || e.IsDir {
		t.Errorf("missing README.md file entry: %+v", seen)
	}
	if e, ok := seen["cmd/app/main.go"]; !ok || e.IsDir {
		t.Errorf("missing cmd/app/main.go: %+v", seen)
	}
	if e, ok := seen["cmd/app/"]; !ok || !e.IsDir {
		t.Errorf("missing cmd/app/ dir entry: %+v", seen)
	}
	for _, forbidden := range []string{"node_modules/pkg/index.js", "ignored.log", "ignored_dir/secret.txt"} {
		if _, ok := seen[forbidden]; ok {
			t.Errorf("unexpected ignored path %q", forbidden)
		}
	}
}

func TestListWorkspaceFilesGitRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("dist/\n*.tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "app.go"), []byte("package src\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dist", "out.js"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scratch.tmp"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "src/app.go", ".gitignore")

	entries, err := ListWorkspaceFiles(context.Background(), dir, 0)
	if err != nil {
		t.Fatalf("ListWorkspaceFiles: %v", err)
	}
	seen := make(map[string]FileEntry)
	for _, e := range entries {
		seen[e.Path] = e
	}
	if _, ok := seen["src/app.go"]; !ok {
		t.Errorf("missing tracked file src/app.go")
	}
	if e, ok := seen["src/"]; !ok || !e.IsDir {
		t.Errorf("missing parent dir src/: %+v", seen)
	}
	if _, ok := seen["dist/out.js"]; ok {
		t.Errorf("gitignored dist/out.js should be excluded")
	}
	if _, ok := seen["scratch.tmp"]; ok {
		t.Errorf("gitignored scratch.tmp should be excluded")
	}
}

func TestFuzzyMatchFiles(t *testing.T) {
	entries := []FileEntry{
		{Path: "README.md"},
		{Path: "internal/cli/tui/model.go"},
		{Path: "internal/cli/tui/input.go"},
		{Path: "internal/cli/tui/", IsDir: true},
		{Path: "cmd/sparrow/main.go"},
		{Path: "model.go"},
	}

	t.Run("empty query prefers shallow paths", func(t *testing.T) {
		got := FuzzyMatchFiles(entries, "", 3)
		if len(got) != 3 {
			t.Fatalf("len = %d, want 3", len(got))
		}
		if got[0].Path != "README.md" && got[0].Path != "model.go" {
			t.Errorf("first shallow entry = %q, expected depth 0 entry", got[0].Path)
		}
	})

	t.Run("exact basename ranks above deep match", func(t *testing.T) {
		got := FuzzyMatchFiles(entries, "model.go", 10)
		if len(got) < 2 {
			t.Fatalf("expected >= 2 matches, got %+v", got)
		}
		if got[0].Path != "model.go" {
			t.Errorf("top match = %q, want model.go", got[0].Path)
		}
	})

	t.Run("subsequence match", func(t *testing.T) {
		got := FuzzyMatchFiles(entries, "tui/inp", 10)
		if len(got) == 0 || got[0].Path != "internal/cli/tui/input.go" {
			t.Errorf("got = %+v, want internal/cli/tui/input.go first", got)
		}
	})

	t.Run("no match", func(t *testing.T) {
		got := FuzzyMatchFiles(entries, "zzzzzz", 10)
		if len(got) != 0 {
			t.Errorf("expected no matches, got %+v", got)
		}
	})
}
