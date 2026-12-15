//go:build windows

package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWindowsNamedLockContention(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sparrow.exe")
	spwTarget := filepath.Join(dir, "spw.exe")
	unlock, err := acquireUpdateLock(target)
	if err != nil {
		t.Fatalf("first acquireUpdateLock: %v", err)
	}
	if _, err := acquireUpdateLock(target); err == nil {
		t.Fatal("expected second acquireUpdateLock to fail while lock is held")
	}
	if _, err := acquireUpdateLock(spwTarget); err == nil {
		t.Fatal("expected spw.exe acquireUpdateLock to share lock with sparrow.exe")
	}
	unlock()

	unlock2, err := acquireUpdateLock(target)
	if err != nil {
		t.Fatalf("re-acquire after unlock: %v", err)
	}
	unlock2()
}

func TestWindowsLiveSelfReplaceHelper(t *testing.T) {
	if os.Getenv("SPARROW_SELFUPDATE_HELPER") != "1" {
		t.Skip("helper process only")
	}
	u, err := NewUpdater()
	if err != nil {
		t.Fatalf("NewUpdater: %v", err)
	}
	u.ReleaseBaseURL = os.Getenv("SPARROW_SELFUPDATE_BASE_URL")
	var out bytes.Buffer
	if err := u.Apply(context.Background(), "v0.2.0", &out); err != nil {
		t.Fatalf("Apply: %v", err)
	}
}

func TestWindowsLiveSelfReplace(t *testing.T) {
	// 1. Build a small v2 binary that prints "sparrow v0.2.0".
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module example.com/sparrowv2\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainSrc := `package main
import "fmt"
func main() { fmt.Println("sparrow v0.2.0") }
`
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	v2Exe := filepath.Join(t.TempDir(), "sparrow.exe")
	buildCmd := exec.Command("go", "build", "-o", v2Exe, ".")
	buildCmd.Dir = srcDir
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build v2 binary: %v\n%s", err, out)
	}
	v2Bytes, err := os.ReadFile(v2Exe)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Serve the v2 zip and checksums.txt over a local HTTP server.
	u := &Updater{GOOS: "windows", GOARCH: runtime.GOARCH}
	archiveName := u.archiveName("0.2.0")
	archive := makeZip(t, "sparrow.exe", v2Bytes)
	sum := sha256.Sum256(archive)
	sums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), archiveName)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case archiveName:
			_, _ = w.Write(archive)
		case checksumsFile:
			_, _ = w.Write([]byte(sums))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 3. Copy the running test executable to installDir\sparrow.exe and run the
	// helper test so Windows locks the running exe while Apply() replaces it.
	installDir := t.TempDir()
	exePath := filepath.Join(installDir, "sparrow.exe")
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	selfBytes, err := os.ReadFile(selfExe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exePath, selfBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(exePath, "-test.run=^TestWindowsLiveSelfReplaceHelper$")
	cmd.Env = append(os.Environ(),
		"SPARROW_SELFUPDATE_HELPER=1",
		"SPARROW_SELFUPDATE_BASE_URL="+srv.URL,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("helper self-replace failed: %v\n%s", err, out)
	}

	// 4. Simulate next startup cleanup and verify no .old files remain.
	CleanupOldBinaryFor(exePath)
	entries, err := os.ReadDir(installDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(strings.ToLower(e.Name()), ".old") {
			t.Errorf("unexpected leftover .old file: %s", e.Name())
		}
	}

	// 5. Execute the replaced binary and verify it is v0.2.0.
	out, err := exec.Command(exePath).CombinedOutput()
	if err != nil {
		t.Fatalf("run replaced binary: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "sparrow v0.2.0") {
		t.Errorf("replaced binary output = %q, want %q", string(out), "sparrow v0.2.0")
	}
}
