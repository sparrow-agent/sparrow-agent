package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLinkedSkillDirectory(t *testing.T) {
	dir, target := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "SKILL.md"), []byte("---\nname: linked\ndescription: test\n---\nhello"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "linked")); err != nil {
		t.Skip(err)
	}
	skills, w := LoadSkillsDirWithWarnings(dir)
	if len(skills) != 1 || skills[0].Frontmatter.Name != "linked" {
		t.Fatalf("skills %v warnings %v", skills, w)
	}
}
func TestResolveCommandCallbacks(t *testing.T) {
	r := NewSlashRegistry()
	calls := 0
	r.AddBuiltin(SlashCommand{Name: "action", Action: func(a string) string { calls++; return a }})
	r.AddBuiltin(SlashCommand{Name: "hybrid", Run: func(a string) (string, string) { calls++; return a, "go" }})
	r.AddBuiltin(SlashCommand{Name: "empty"})
	for _, name := range []string{"action", "hybrid"} {
		if prompt, handled, err := r.Resolve("/" + name); !handled || prompt != "" || err != nil || calls != 0 {
			t.Fatalf("Resolve %s: %q %v %v calls=%d", name, prompt, handled, err, calls)
		}
	}
	for i, cmd := range []string{"/action\rfirst\nsecond", "/hybrid\nfirst\nsecond", "/action\r\nfirst\nsecond"} {
		out, err := r.ResolveOutcome(cmd)
		if err != nil || out.Message != "first\nsecond" || calls != i+1 {
			t.Fatalf("%q: %+v %v calls=%d", cmd, out, err, calls)
		}
	}
	if _, err := r.ResolveOutcome("/empty"); err == nil {
		t.Error("missing callback accepted")
	}
}
