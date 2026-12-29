//go:build !windows

package workspace

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// BenchmarkCaptureTracked measures baseline capture only, excluding setup.
func BenchmarkCaptureTracked(b *testing.B) {
	root := b.TempDir()
	for i := 0; i < 10000; i++ {
		dir := filepath.Join(root, fmt.Sprintf("pkg%d", i/100))
		if i%100 == 0 {
			if err := os.Mkdir(dir, 0755); err != nil {
				b.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d", i)), []byte("tracked\n"), 0644); err != nil {
			b.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init"}, {"add", "."}, {"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatal(err, string(out))
		}
	}
	for b.Loop() {
		if _, err := CaptureBaseline(b.Context(), root, BaselineOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}

func TestCleanTrackedModes(t *testing.T) {
	repo := initWorkspaceRepo(t)
	p := filepath.Join(repo, "tracked.txt")
	if err := os.Chmod(p, 0644); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	initial, err := CaptureBaseline(ctx, repo, BaselineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0600); err != nil {
		t.Fatal(err)
	}
	base, err := CaptureBaseline(ctx, repo, BaselineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := base.Files["tracked.txt"]; ok {
		t.Fatal("clean file content was captured")
	}
	if base.ID == initial.ID {
		t.Error("permission change omitted from baseline identity")
	}
	mgr := NewManager(base, t.TempDir())
	cand, err := mgr.CreateCandidate(ctx, "mode")
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Destroy(ctx, cand)
	target := filepath.Join(cand.Dir, "tracked.txt")
	st, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0600 {
		t.Errorf("candidate mode %o", st.Mode().Perm())
	}
	writeFile(t, target, "edited")
	ps, _, err := mgr.FreezeCandidate(ctx, cand)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps.Changes) != 1 || ps.Changes[0].BeforeMode != 0600 || ps.Changes[0].AfterMode != 0600 {
		t.Fatalf("wrong modes: %+v", ps.Changes)
	}
}

func TestCleanModesRefuseSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "outside")
	writeFile(t, target, "unchanged")
	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "file")); err != nil {
		t.Fatal(err)
	}
	base := &Baseline{CleanModes: map[string]os.FileMode{"file": 0o644}}
	if err := ApplyBaselineOverlay(base, dir); err == nil {
		t.Fatal("expected non-regular path to be rejected")
	}
	st, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatal("symlink target permissions changed")
	}
}
