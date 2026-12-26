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

func setTestHomeDir(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

func TestIsFilesystemPathQuery(t *testing.T) {
	cases := []struct {
		query string
		want  bool
	}{
		{"", false},
		{"main.go", false},
		{"internal/cli/", false},
		{"./foo", false},
		{"~foo", false},
		{"/", true},
		{"/Users/dev/file.go", true},
		{"~", true},
		{"~/", true},
		{"~/docs/a.md", true},
		{`~\docs\a.md`, true},
		{"C:/Users/dev", true},
		{`C:\Users\dev`, true},
	}
	for _, tc := range cases {
		if got := IsFilesystemPathQuery(tc.query); got != tc.want {
			t.Errorf("IsFilesystemPathQuery(%q) = %v, want %v", tc.query, got, tc.want)
		}
	}
}

func TestSplitFilesystemPathQuery(t *testing.T) {
	home := t.TempDir()
	setTestHomeDir(t, home)

	t.Run("unix root and nested", func(t *testing.T) {
		d, fs, b, ok := SplitFilesystemPathQuery("/")
		if !ok || d != "/" || fs != filepath.FromSlash("/") || b != "" {
			t.Errorf("Split(/) = (%q, %q, %q, %v)", d, fs, b, ok)
		}
		d, fs, b, ok = SplitFilesystemPathQuery("/a/b")
		if !ok || d != "/a/" || fs != filepath.FromSlash("/a/") || b != "b" {
			t.Errorf("Split(/a/b) = (%q, %q, %q, %v)", d, fs, b, ok)
		}
		d, fs, b, ok = SplitFilesystemPathQuery("/a/b/")
		if !ok || d != "/a/b/" || fs != filepath.FromSlash("/a/b/") || b != "" {
			t.Errorf("Split(/a/b/) = (%q, %q, %q, %v)", d, fs, b, ok)
		}
	})

	t.Run("home dir", func(t *testing.T) {
		d, fs, b, ok := SplitFilesystemPathQuery("~/")
		if !ok || d != "~/" || fs != home || b != "" {
			t.Errorf("Split(~/) = (%q, %q, %q, %v), want home=%q", d, fs, b, ok, home)
		}
		d, fs, b, ok = SplitFilesystemPathQuery("~/sub/f")
		wantFS := filepath.Join(home, "sub")
		if !ok || d != "~/sub/" || fs != wantFS || b != "f" {
			t.Errorf("Split(~/sub/f) = (%q, %q, %q, %v), want fs=%q", d, fs, b, ok, wantFS)
		}
		if _, _, _, ok := SplitFilesystemPathQuery("~"); ok {
			t.Errorf("Split(~) should return ok=false")
		}
	})

	t.Run("windows drive path", func(t *testing.T) {
		d, fs, b, ok := SplitFilesystemPathQuery(`C:\Users\ge`)
		if !ok || d != "C:/Users/" || fs != filepath.FromSlash("C:/Users/") || b != "ge" {
			t.Errorf("Split(windows) = (%q, %q, %q, %v)", d, fs, b, ok)
		}
		d, fs, b, ok = SplitFilesystemPathQuery("C:/Users/ge")
		if !ok || d != "C:/Users/" || fs != filepath.FromSlash("C:/Users/") || b != "ge" {
			t.Errorf("Split(windows slash) = (%q, %q, %q, %v)", d, fs, b, ok)
		}
	})
}

func TestListDirectoryEntriesAndMatch(t *testing.T) {
	root := t.TempDir()
	subDir := filepath.Join(root, "real_dir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "alpha.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".secret"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink to directory should be reported as IsDir=true with trailing slash.
	if err := os.Symlink(subDir, filepath.Join(root, "link_dir")); err != nil {
		t.Logf("skipping symlink assertion: %v", err)
	}

	raw, err := ListDirectoryEntries(root)
	if err != nil {
		t.Fatalf("ListDirectoryEntries: %v", err)
	}
	byName := make(map[string]FileEntry)
	for _, e := range raw {
		byName[e.Path] = e
	}
	if e, ok := byName[".secret"]; !ok || e.IsDir {
		t.Errorf("ListDirectoryEntries should retain dotfile .secret: %+v", raw)
	}
	if e, ok := byName["real_dir/"]; !ok || !e.IsDir {
		t.Errorf("missing real_dir/: %+v", raw)
	}
	if _, err := os.Lstat(filepath.Join(root, "link_dir")); err == nil {
		if e, ok := byName["link_dir/"]; !ok || !e.IsDir {
			t.Errorf("symlink to dir should have trailing slash and IsDir=true: %+v", raw)
		}
	}

	// Default hides dotfiles and matches basename only (not displayDir chars).
	visible := MatchDirectoryEntries(raw, "/xyz_unique_dir/", "", 50)
	for _, e := range visible {
		if filepath.Base(e.Path) == ".secret" {
			t.Errorf("dotfile should be hidden when baseQuery has no leading dot: %+v", visible)
		}
		if !filepath.IsAbs(e.Path) && e.Path[:len("/xyz_unique_dir/")] != "/xyz_unique_dir/" {
			t.Errorf("expected displayDir prefix, got %q", e.Path)
		}
	}
	if got := MatchDirectoryEntries(raw, "/xyz_unique_dir/", "xyz", 50); len(got) != 0 {
		t.Errorf("MatchDirectoryEntries must not match chars from displayDir, got %+v", got)
	}
	hidden := MatchDirectoryEntries(raw, "/xyz_unique_dir/", ".", 50)
	foundSecret := false
	for _, e := range hidden {
		if e.Path == "/xyz_unique_dir/.secret" {
			foundSecret = true
		}
	}
	if !foundSecret {
		t.Errorf("expected /xyz_unique_dir/.secret when baseQuery starts with '.', got %+v", hidden)
	}
	// Ensure raw entries were not mutated with displayDir prefix.
	for _, e := range raw {
		if e.Path == "/xyz_unique_dir/alpha.txt" {
			t.Fatalf("MatchDirectoryEntries mutated rawEntries: %+v", raw)
		}
	}
}

func TestGitCompletionReservesDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := exec.Command("git", "init", "-q", dir).Run(); err != nil {
		t.Skip(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "z"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a", "b", "c", "z/a", "z/b", "z/with space"} {
		if err := os.WriteFile(filepath.Join(dir, p), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, limit := range []int{2, 4, 20} {
		entries, ok := listFilesViaGit(t.Context(), dir, limit)
		dirs := 0
		for _, e := range entries {
			if e.IsDir && e.Path == "z/" {
				dirs++
			}
		}
		if !ok || dirs != 1 || len(entries) != min(7, limit) {
			t.Errorf("limit %d: %v", limit, entries)
		}
	}
}

func TestDirectoryCompletionStableSubset(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"z", "c", "b", "a"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, name+"dir"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	got, err := listDirectoryEntries(dir, 3)
	if err != nil || len(got) != 3 || got[0].Path != "a" || got[1].Path != "adir/" || got[2].Path != "b" {
		t.Fatalf("subset=%v error=%v", got, err)
	}
}
