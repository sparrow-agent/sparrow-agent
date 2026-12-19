package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

func TestBuildUserContentInDirFileMentions(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "my doc.md"), []byte("# Hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pic.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("file and dir with trailing punctuation", func(t *testing.T) {
		content, err := BuildUserContentInDir("看看 @main.go，还有 @pkg/。", dir)
		if err != nil {
			t.Fatalf("BuildUserContentInDir: %v", err)
		}
		if len(content) != 1 {
			t.Fatalf("len(content) = %d, want 1", len(content))
		}
		txt := agentcore.ContentToText(content)
		if !strings.Contains(txt, "<referenced-files>") {
			t.Fatalf("missing <referenced-files> in %q", txt)
		}
		if !strings.Contains(txt, "- file: main.go\n") {
			t.Errorf("missing file ref main.go in %q", txt)
		}
		if !strings.Contains(txt, "- dir: pkg/\n") {
			t.Errorf("missing dir ref pkg/ in %q", txt)
		}
	})

	t.Run("quoted path with spaces", func(t *testing.T) {
		content, err := BuildUserContentInDir(`read @"my doc.md" please`, dir)
		if err != nil {
			t.Fatalf("BuildUserContentInDir: %v", err)
		}
		txt := agentcore.ContentToText(content)
		if !strings.Contains(txt, "- file: my doc.md\n") {
			t.Errorf("missing quoted file ref in %q", txt)
		}
	})

	t.Run("image via @path attaches ImageContent", func(t *testing.T) {
		content, err := BuildUserContentInDir("inspect @pic.png", dir)
		if err != nil {
			t.Fatalf("BuildUserContentInDir: %v", err)
		}
		assertTextThenImage(t, content, "inspect @pic.png", "image/png")
		txt := agentcore.ContentToText(content)
		if strings.Contains(txt, "<referenced-files>") {
			t.Errorf("image-only mention should not add <referenced-files>: %q", txt)
		}
	})

	t.Run("email and nonexistent @tokens stay literal", func(t *testing.T) {
		prompt := "contact user@example.com or @nonexistent.txt or @Override"
		content, err := BuildUserContentInDir(prompt, dir)
		if err != nil {
			t.Fatalf("BuildUserContentInDir: %v", err)
		}
		if len(content) != 1 {
			t.Fatalf("len(content) = %d, want 1", len(content))
		}
		txt := agentcore.ContentToText(content)
		if txt != prompt {
			t.Errorf("got %q, want verbatim %q", txt, prompt)
		}
	})

	t.Run("combined @image and @file", func(t *testing.T) {
		content, err := BuildUserContentInDir("see @image:pic.png and @main.go", dir)
		if err != nil {
			t.Fatalf("BuildUserContentInDir: %v", err)
		}
		assertTextThenImage(t, content, "main.go", "image/png")
		txt := agentcore.ContentToText(content)
		if !strings.Contains(txt, "<referenced-files>") || !strings.Contains(txt, "- file: main.go") {
			t.Errorf("missing <referenced-files> in %q", txt)
		}
	})

	t.Run("deduplicates repeated mentions", func(t *testing.T) {
		content, err := BuildUserContentInDir("@main.go and again @main.go", dir)
		if err != nil {
			t.Fatalf("BuildUserContentInDir: %v", err)
		}
		txt := agentcore.ContentToText(content)
		if c := strings.Count(txt, "- file: main.go"); c != 1 {
			t.Errorf("count(- file: main.go) = %d, want 1 in %q", c, txt)
		}
	})
}
