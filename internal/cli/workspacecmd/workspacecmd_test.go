package workspacecmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/workspace"
)

func TestWorkspaceApplyBundleCLI(t *testing.T) {
	repo := t.TempDir()
	t.Setenv("SPARROW_HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := []byte("before\n")
	after := []byte("after from bundle\n")
	ps := &workspace.PatchSet{
		BaselineID: "b1", CandidateID: "c1",
		Changes: []workspace.FileChange{{
			Kind: workspace.ChangeModify, Path: "a.txt",
			BeforeKind: workspace.KindFile, AfterKind: workspace.KindFile,
			BeforeMode: 0o644, AfterMode: 0o644, BeforeBytes: before, AfterBytes: after,
		}},
	}
	bSum := sha256.Sum256(before)
	ps.Changes[0].BeforeDig = hex.EncodeToString(bSum[:])

	bundlePath, err := workspace.SavePatchBundle(filepath.Join(t.TempDir(), "bundles"), ps)
	if err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	if code := Run([]string{"apply", bundlePath, "--root", repo}, &out, &errOut); code != 0 {
		t.Fatalf("apply code=%d errOut=%s", code, errOut.String())
	}
	got, _ := os.ReadFile(filepath.Join(repo, "a.txt"))
	if string(got) != string(after) {
		t.Fatalf("bundle CLI apply result = %q", got)
	}

	// Replaying onto changed file conflicts -> exit 1, target untouched.
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("user new state\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := Run([]string{"apply", bundlePath, "--root=" + repo}, &out, &errOut); code != 1 {
		t.Fatalf("conflicting replay exit = %d, want 1", code)
	}
	got, _ = os.ReadFile(filepath.Join(repo, "a.txt"))
	if string(got) != "user new state\n" {
		t.Fatalf("conflicting replay overwrote user state: %q", got)
	}

	// Usage errors exit 2.
	if code := Run([]string{"apply"}, &out, &errOut); code != 2 {
		t.Fatalf("missing bundle arg exit = %d, want 2", code)
	}
	if code := Run([]string{"bogus"}, &out, &errOut); code != 2 {
		t.Fatalf("unknown subcommand exit = %d, want 2", code)
	}
	if code := Run([]string{"--help"}, &out, &errOut); code != 0 {
		t.Fatalf("help exit = %d, want 0", code)
	}
	if !strings.Contains(errOut.String(), "missing <bundle.json>") {
		t.Fatalf("expected usage error detail, got %q", errOut.String())
	}
}
