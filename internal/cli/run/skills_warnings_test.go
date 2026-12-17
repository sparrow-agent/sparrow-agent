package run

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// TestWriteSkillWarnings verifies the stderr-facing helper writes the grouped
// block, skips empty input, and tolerates a nil writer.
func TestWriteSkillWarnings(t *testing.T) {
	warnings := []runtime.SkillWarning{
		{Path: "/b/SKILL.md", Reason: "bad name"},
		{Path: "/a/SKILL.md", Reason: "long description"},
	}
	var buf bytes.Buffer
	WriteSkillWarnings(&buf, warnings)
	want := "[Skill warnings]\n  /a/SKILL.md\n    long description\n  /b/SKILL.md\n    bad name\n"
	if buf.String() != want {
		t.Errorf("WriteSkillWarnings output:\n%q\nwant:\n%q", buf.String(), want)
	}
	buf.Reset()
	WriteSkillWarnings(&buf, nil)
	if buf.Len() != 0 {
		t.Errorf("empty warnings wrote %q, want nothing", buf.String())
	}
	WriteSkillWarnings(nil, warnings) // must not panic
}

// TestSetupEnvCarriesSkillWarnings verifies SetupEnv attaches structured skill
// diagnostics to Env instead of printing them to stderr itself.
func TestSetupEnvCarriesSkillWarnings(t *testing.T) {
	home := t.TempDir()
	skillsDir := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("SPARROW_SKILLS_DIR", skillsDir)
	badPath := filepath.Join(skillsDir, "bad_name.md")
	if err := os.WriteFile(badPath, []byte("---\nname: Bad_Name\ndescription: ok\n---\nbody"), 0o644); err != nil {
		t.Fatal(err)
	}
	env, err := SetupEnv("openrouter/free", "", "", "", "", true /*noTools*/, false /*noSkills*/, "", nil, false /*memEnabled*/, ToolPolicy{}, "")
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	found := false
	for _, w := range env.SkillWarnings {
		if w.Path == badPath && strings.Contains(w.Reason, "contains invalid characters") {
			found = true
		}
	}
	if !found {
		t.Fatalf("env.SkillWarnings = %+v, want warning for %s", env.SkillWarnings, badPath)
	}
}
