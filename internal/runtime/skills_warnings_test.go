package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFormatSkillWarnings verifies grouping by path, sorted path order, and the
// empty-input contract used by both the TUI startup block and stderr drivers.
func TestFormatSkillWarnings(t *testing.T) {
	if got := FormatSkillWarnings(nil); got != "" {
		t.Errorf("FormatSkillWarnings(nil) = %q, want empty", got)
	}
	got := FormatSkillWarnings([]SkillWarning{
		{Path: "/b/SKILL.md", Reason: "bad name"},
		{Path: "/a/SKILL.md", Reason: "long description"},
		{Path: "/b/SKILL.md", Reason: "second issue"},
		{Path: "/c/SKILL.md", Reason: "line one\nline two\tmore"},
	})
	want := "[Skill warnings]\n  /a/SKILL.md\n    long description\n  /b/SKILL.md\n    bad name\n    second issue\n  /c/SKILL.md\n    line one line two more"
	if got != want {
		t.Errorf("FormatSkillWarnings:\n%s\nwant:\n%s", got, want)
	}
}

// TestLoadSkillsDirWithWarnings verifies spec violations and malformed files are
// reported as structured warnings (path + reason) while valid/warned skills are
// still loaded.
func TestLoadSkillsDirWithWarnings(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	goodPath := write("good.md", "---\nname: good\ndescription: ok\n---\nbody")
	badNamePath := write("bad_name.md", "---\nname: Bad_Name\ndescription: ok\n---\nbody")
	longDescPath := write("long-desc.md", "---\nname: long-desc\ndescription: "+strings.Repeat("b", 1200)+"\n---\nbody")
	brokenPath := write("broken.md", "---\nname: broken\n---\nbody")

	skills, warnings := LoadSkillsDirWithWarnings(dir)
	if len(skills) != 3 {
		t.Fatalf("loaded %d skills, want 3 (good, bad_name, long-desc): %+v", len(skills), skills)
	}
	if len(warnings) != 3 {
		t.Fatalf("got %d warnings, want 3: %+v", len(warnings), warnings)
	}
	byPath := make(map[string]string, len(warnings))
	for _, w := range warnings {
		byPath[w.Path] = w.Reason
	}
	if !strings.Contains(byPath[badNamePath], "contains invalid characters") {
		t.Errorf("bad name warning = %q", byPath[badNamePath])
	}
	if !strings.Contains(byPath[longDescPath], "description exceeds 1024 characters") {
		t.Errorf("long description warning = %q", byPath[longDescPath])
	}
	if !strings.Contains(byPath[brokenPath], "missing required 'description'") {
		t.Errorf("broken skill warning = %q", byPath[brokenPath])
	}
	if _, ok := byPath[goodPath]; ok {
		t.Errorf("valid skill %s must not produce a warning", goodPath)
	}
	// Warnings carry bare reasons; the path is a separate field so the UI can
	// group reasons under one file heading.
	for _, w := range warnings {
		if strings.HasPrefix(w.Reason, "skill ") {
			t.Errorf("warning reason should not repeat the path prefix: %q", w.Reason)
		}
	}
	block := FormatSkillWarnings(warnings)
	for _, path := range []string{badNamePath, longDescPath, brokenPath} {
		if !strings.Contains(block, path) {
			t.Errorf("formatted block missing path %s:\n%s", path, block)
		}
	}
}
