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

func TestBuildUserContentAbsoluteAndHomeMentions(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	extDir := filepath.Join(outside, "ext dir")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extFile := filepath.Join(outside, "notes.txt")
	if err := os.WriteFile(extFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	spacedFile := filepath.Join(extDir, "my note.md")
	if err := os.WriteFile(spacedFile, []byte("# Ext"), 0o644); err != nil {
		t.Fatal(err)
	}
	extImg := filepath.Join(outside, "shot.png")
	if err := os.WriteFile(extImg, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("absolute file and dir outside baseDir with punctuation", func(t *testing.T) {
		prompt := "看看 @" + extFile + "，还有 @" + extDir + "。"
		if strings.ContainsAny(extDir, " \t") {
			prompt = "看看 @" + extFile + `，还有 @"` + extDir + `"`
		}
		content, refs, err := BuildUserContentWithRefs(prompt, workspace)
		if err != nil {
			t.Fatalf("BuildUserContentWithRefs: %v", err)
		}
		txt := agentcore.ContentToText(content)
		if !strings.Contains(txt, "- file: "+extFile+"\n") {
			t.Errorf("missing abs file ref in %q", txt)
		}
		if !strings.Contains(txt, "- dir: "+extDir) {
			t.Errorf("missing abs dir ref in %q", txt)
		}
		if len(refs) != 2 {
			t.Fatalf("refs len = %d, want 2: %+v", len(refs), refs)
		}
		if refs[0].Path != filepath.Clean(extFile) || refs[0].IsDir {
			t.Errorf("refs[0] = %+v", refs[0])
		}
		if refs[1].Path != filepath.Clean(extDir) || !refs[1].IsDir {
			t.Errorf("refs[1] = %+v", refs[1])
		}
	})

	t.Run("quoted absolute path with spaces", func(t *testing.T) {
		content, refs, err := BuildUserContentWithRefs(`read @"`+spacedFile+`" please`, workspace)
		if err != nil {
			t.Fatalf("BuildUserContentWithRefs: %v", err)
		}
		txt := agentcore.ContentToText(content)
		if !strings.Contains(txt, "- file: "+spacedFile+"\n") {
			t.Errorf("missing quoted abs file ref in %q", txt)
		}
		if len(refs) != 1 || refs[0].Path != filepath.Clean(spacedFile) {
			t.Errorf("refs = %+v, want [%q]", refs, filepath.Clean(spacedFile))
		}
	})

	t.Run("absolute image attaches ImageContent without referenced-files", func(t *testing.T) {
		content, refs, err := BuildUserContentWithRefs("inspect @"+extImg, workspace)
		if err != nil {
			t.Fatalf("BuildUserContentWithRefs: %v", err)
		}
		assertTextThenImage(t, content, "inspect @"+extImg, "image/png")
		if len(refs) != 0 {
			t.Errorf("expected no file refs for image-only mention, got %+v", refs)
		}
		if strings.Contains(agentcore.ContentToText(content), "<referenced-files>") {
			t.Errorf("image-only mention should not add <referenced-files>")
		}
	})

	t.Run("home dir mention expands to absolute path", func(t *testing.T) {
		home := t.TempDir()
		setTestHomeDir(t, home)
		homeFile := filepath.Join(home, "todo.txt")
		if err := os.WriteFile(homeFile, []byte("buy milk"), 0o644); err != nil {
			t.Fatal(err)
		}
		content, refs, err := BuildUserContentWithRefs("check @~/todo.txt and again @"+homeFile, workspace)
		if err != nil {
			t.Fatalf("BuildUserContentWithRefs: %v", err)
		}
		txt := agentcore.ContentToText(content)
		if !strings.Contains(txt, "- file: "+filepath.Clean(homeFile)+"\n") {
			t.Errorf("expected expanded home path in <referenced-files>, got %q", txt)
		}
		if c := strings.Count(txt, "- file: "+filepath.Clean(homeFile)); c != 1 {
			t.Errorf("expected deduplicated ref, got count=%d in %q", c, txt)
		}
		if len(refs) != 1 || refs[0].Path != filepath.Clean(homeFile) {
			t.Errorf("refs = %+v, want [%q]", refs, filepath.Clean(homeFile))
		}
	})

	t.Run("root dir mention preserved as slash", func(t *testing.T) {
		if _, err := os.Stat("/"); err != nil {
			t.Skip("no / directory")
		}
		content, refs, err := BuildUserContentWithRefs("list @/ please", workspace)
		if err != nil {
			t.Fatalf("BuildUserContentWithRefs: %v", err)
		}
		txt := agentcore.ContentToText(content)
		if !strings.Contains(txt, "- dir: /\n") {
			t.Errorf("expected '- dir: /', got %q", txt)
		}
		if strings.Contains(txt, "- dir: ./") {
			t.Errorf("root dir must not collapse to ./ in %q", txt)
		}
		if len(refs) != 1 || !refs[0].IsDir {
			t.Errorf("refs = %+v", refs)
		}
	})
}
