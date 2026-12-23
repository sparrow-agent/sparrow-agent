package runtime

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type countingReader struct {
	r *bytes.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func TestParseSkillFrontmatter_StreamingLargeBody(t *testing.T) {
	body := strings.Repeat("x", 1024*1024+128)
	raw := []byte("---\nname: big-skill\ndescription: large body skill\nallowed-tools: read, bash\n---\n" + body)
	cr := &countingReader{r: bytes.NewReader(raw)}

	sk, warns, err := ParseSkillFrontmatter("/tmp/big-skill/SKILL.md", cr)
	if err != nil {
		t.Fatalf("ParseSkillFrontmatter: %v", err)
	}
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %+v", warns)
	}
	if sk.Frontmatter.Name != "big-skill" || sk.Frontmatter.Description != "large body skill" {
		t.Fatalf("unexpected frontmatter: %+v", sk.Frontmatter)
	}
	if sk.Body != "" {
		t.Fatalf("expected empty Body after streaming frontmatter parse, got %d bytes", len(sk.Body))
	}
	if cr.n >= 16*1024 {
		t.Fatalf("expected streaming read << 1 MiB, read %d bytes", cr.n)
	}
}

func TestParseSkillFrontmatter_LimitsAndErrors(t *testing.T) {
	// Over 64 KiB frontmatter must fail.
	huge := "---\ndescription: " + strings.Repeat("a", maxSkillFrontmatterBytes+10) + "\n---\nbody"
	if _, _, err := ParseSkillFrontmatter("huge.md", strings.NewReader(huge)); err == nil || !strings.Contains(err.Error(), "64 KiB") {
		t.Fatalf("expected 64 KiB limit error, got %v", err)
	}

	// Exact boundary at 64 KiB with closing "---\r\n" should succeed (frontmatter parsed, warning for long desc).
	header := "description: "
	padLen := maxSkillFrontmatterBytes - len(header) - 2 // "\r\n"
	exact := "---\r\n" + header + strings.Repeat("b", padLen) + "\r\n---\r\nbody"
	if sk, _, err := ParseSkillFrontmatter("exact.md", strings.NewReader(exact)); err != nil || sk == nil {
		t.Fatalf("expected exact 64 KiB boundary frontmatter to parse, got sk=%v err=%v", sk, err)
	}

	// Missing opening fence.
	if _, _, err := ParseSkillFrontmatter("plain.md", strings.NewReader("no fence")); err == nil {
		t.Fatal("expected error for missing frontmatter fence")
	}

	// Unterminated frontmatter.
	if _, _, err := ParseSkillFrontmatter("unterm.md", strings.NewReader("---\ndescription: x\n")); err == nil || !strings.Contains(err.Error(), "unterminated") {
		t.Fatalf("expected unterminated error, got %v", err)
	}
}

func TestSkillLoadBody_LazyAndConcurrent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lazy", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	wantBody := "Follow these instructions: $ARGUMENTS"
	if err := os.WriteFile(path, []byte("---\nname: lazy\ndescription: lazy skill\n---\n\n"+wantBody+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	skills, warns := LoadSkillsDirWithWarnings(dir)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %+v", warns)
	}
	if len(skills) != 1 {
		t.Fatalf("got %d skills, want 1", len(skills))
	}
	sk := skills[0]
	if sk.Body != "" {
		t.Fatalf("LoadSkillsDirWithWarnings must not cache Body, got %d bytes", len(sk.Body))
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := sk.LoadBody()
			if err != nil {
				t.Errorf("LoadBody: %v", err)
			}
			if got != wantBody {
				t.Errorf("LoadBody = %q, want %q", got, wantBody)
			}
		}()
	}
	wg.Wait()

	// SlashCommand expands lazily.
	if expanded := sk.SlashCommand().Expand("now"); expanded != "Follow these instructions: now" {
		t.Fatalf("SlashCommand.Expand = %q", expanded)
	}
	// SubAgentSpec loads body lazily.
	spec := sk.SubAgentSpec(nil, nil)
	if spec.SystemPrompt != wantBody {
		t.Fatalf("SubAgentSpec.SystemPrompt = %q, want %q", spec.SystemPrompt, wantBody)
	}
}

func TestLoadSkillsDirWithWarnings_DuplicateNestedWins(t *testing.T) {
	dir := t.TempDir()
	flat := filepath.Join(dir, "dup.md")
	nested := filepath.Join(dir, "dup", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(flat, []byte("---\nname: dup\ndescription: flat\n---\nflat body"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nested, []byte("---\nname: dup\ndescription: nested\n---\nnested body"), 0o644); err != nil {
		t.Fatal(err)
	}

	skills, warns := LoadSkillsDirWithWarnings(dir)
	if len(skills) != 1 {
		t.Fatalf("got %d skills, want 1", len(skills))
	}
	if skills[0].Frontmatter.Description != "nested" || skills[0].Path != nested {
		t.Fatalf("expected nested skill to win, got %+v", skills[0])
	}
	if len(warns) != 1 || warns[0].Path != flat || !strings.Contains(warns[0].Reason, "shadowed") {
		t.Fatalf("expected shadow warning for flat skill, got %+v", warns)
	}
}

func TestSkillLoadBody_MissingFileDegradesGracefully(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vanish", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("---\nname: vanish\ndescription: disappears\n---\nsecret body"), 0o644); err != nil {
		t.Fatal(err)
	}
	skills, warns := LoadSkillsDirWithWarnings(dir)
	if len(warns) != 0 || len(skills) != 1 {
		t.Fatalf("unexpected load result: skills=%d warns=%+v", len(skills), warns)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	if _, err := skills[0].LoadBody(); err == nil {
		t.Fatal("expected LoadBody error after file removal")
	}
	if got := skills[0].SlashCommand().Expand(""); got != "" {
		t.Fatalf("expected empty fallback body on SlashCommand.Expand, got %q", got)
	}
	if spec := skills[0].SubAgentSpec(nil, nil); spec.SystemPrompt != "" {
		t.Fatalf("expected empty fallback SystemPrompt on SubAgentSpec, got %q", spec.SystemPrompt)
	}
}
