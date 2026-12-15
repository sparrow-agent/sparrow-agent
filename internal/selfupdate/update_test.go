package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchiveName(t *testing.T) {
	tests := []struct {
		goos, goarch, want string
	}{
		{"darwin", "arm64", "sparrow_0.4.0_Darwin_arm64.tar.gz"},
		{"darwin", "amd64", "sparrow_0.4.0_Darwin_x86_64.tar.gz"},
		{"linux", "amd64", "sparrow_0.4.0_Linux_x86_64.tar.gz"},
		{"linux", "386", "sparrow_0.4.0_Linux_i386.tar.gz"},
		{"windows", "amd64", "sparrow_0.4.0_Windows_x86_64.zip"},
		{"windows", "arm64", "sparrow_0.4.0_Windows_arm64.zip"},
	}
	for _, tt := range tests {
		u := &Updater{GOOS: tt.goos, GOARCH: tt.goarch}
		if got := u.archiveName("0.4.0"); got != tt.want {
			t.Errorf("archiveName(%s/%s) = %q, want %q", tt.goos, tt.goarch, got, tt.want)
		}
	}
}

func TestChecksumFor(t *testing.T) {
	sums := []byte("abc123  sparrow_0.4.0_Linux_x86_64.tar.gz\ndef456  sparrow_0.4.0_Darwin_arm64.tar.gz\n")
	got, err := checksumFor(sums, "sparrow_0.4.0_Darwin_arm64.tar.gz")
	if err != nil || got != "def456" {
		t.Errorf("checksumFor = (%q,%v), want (def456,nil)", got, err)
	}
	if _, err := checksumFor(sums, "missing.tar.gz"); err == nil {
		t.Error("expected error for missing archive")
	}
}

func TestExtractBinaryTarGz(t *testing.T) {
	want := []byte("#!fake sparrow binary")
	archive := makeTarGz(t, "sparrow", want)
	got, err := extractBinary(archive, "sparrow", false)
	if err != nil {
		t.Fatalf("extractBinary: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("extracted = %q, want %q", got, want)
	}
	if _, err := extractBinary(archive, "nope", false); err == nil {
		t.Error("expected error for missing binary")
	}
}

func TestExtractBinaryZip(t *testing.T) {
	want := []byte("fake windows PE binary")
	archive := makeZip(t, "sparrow.exe", want)
	got, err := extractBinary(archive, "sparrow.exe", true)
	if err != nil {
		t.Fatalf("extractBinary(zip): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("extracted = %q, want %q", got, want)
	}
	if _, err := extractBinary(archive, "nope.exe", true); err == nil {
		t.Error("expected error for missing binary in zip")
	}
}

func TestReplaceAtomic(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sparrow")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	u := &Updater{ExecPath: target}
	newBin := []byte("new binary content")
	if err := u.replace(newBin); err != nil {
		t.Fatalf("replace: %v", err)
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, newBin) {
		t.Errorf("after replace = %q, want %q", got, newBin)
	}
	// No leftover temp files in the directory.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("expected 1 file after replace, got %d", len(entries))
	}
}

func TestApplyEndToEnd(t *testing.T) {
	binary := []byte("brand new sparrow v0.4.0")
	archive := makeTarGz(t, "sparrow", binary)
	sum := sha256.Sum256(archive)
	archiveName := "sparrow_0.4.0_Linux_x86_64.tar.gz"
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

	dir := t.TempDir()
	target := filepath.Join(dir, "sparrow")
	_ = os.WriteFile(target, []byte("old"), 0o755)

	u := &Updater{
		HTTPClient:     srv.Client(),
		Repo:           "sparrow-agent/sparrow-agent",
		ReleaseBaseURL: srv.URL,
		GOOS:           "linux",
		GOARCH:         "amd64",
		ExecPath:       target,
	}
	if err := u.Apply(context.Background(), "v0.4.0", &bytes.Buffer{}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, binary) {
		t.Errorf("target after Apply = %q, want %q", got, binary)
	}
}

func TestApplyChecksumMismatch(t *testing.T) {
	archive := makeTarGz(t, "sparrow", []byte("real content"))
	archiveName := "sparrow_0.4.0_Linux_x86_64.tar.gz"
	// Wrong checksum on purpose.
	sums := "0000000000000000000000000000000000000000000000000000000000000000  " + archiveName + "\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case archiveName:
			_, _ = w.Write(archive)
		case checksumsFile:
			_, _ = w.Write([]byte(sums))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	target := filepath.Join(dir, "sparrow")
	_ = os.WriteFile(target, []byte("old"), 0o755)

	u := &Updater{
		HTTPClient:     srv.Client(),
		ReleaseBaseURL: srv.URL,
		GOOS:           "linux",
		GOARCH:         "amd64",
		ExecPath:       target,
	}
	if err := u.Apply(context.Background(), "v0.4.0", &bytes.Buffer{}); err == nil {
		t.Fatal("expected checksum mismatch error")
	}
	// Target must be untouched on checksum failure.
	if got, _ := os.ReadFile(target); string(got) != "old" {
		t.Errorf("target modified despite checksum failure: %q", got)
	}
}

func TestReplaceWindowsRenameThenReplace(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sparrow.exe")
	if err := os.WriteFile(target, []byte("old-exe"), 0o644); err != nil {
		t.Fatal(err)
	}

	u := &Updater{
		GOOS:     "windows",
		ExecPath: target,
		lockFn:   func(string) (func(), error) { return func() {}, nil },
	}
	newBin := []byte("new-exe")
	if err := u.replace(newBin); err != nil {
		t.Fatalf("replace: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, newBin) {
		t.Errorf("target = %q, want %q", got, newBin)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("expected 1 file after replace, got %d", len(entries))
	}
}

func TestReplaceWindowsRollbackOnStep2Failure(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sparrow.exe")
	orig := []byte("original-exe")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}

	calls := 0
	u := &Updater{
		GOOS:     "windows",
		ExecPath: target,
		lockFn:   func(string) (func(), error) { return func() {}, nil },
		renameFn: func(oldpath, newpath string) error {
			calls++
			// Step 1: target -> target.old (succeeds)
			// Step 2: tmp -> target (injected failure)
			// Step 3: target.old -> target (rollback, succeeds)
			if calls == 2 {
				return errors.New("injected step 2 rename failure")
			}
			return os.Rename(oldpath, newpath)
		},
	}

	err := u.replace([]byte("new-exe"))
	if err == nil {
		t.Fatal("expected error when step 2 rename fails")
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("read restored target: %v", readErr)
	}
	if !bytes.Equal(got, orig) {
		t.Errorf("target after rollback = %q, want %q", got, orig)
	}
	if _, statErr := os.Stat(target + ".old"); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("expected .old to be rolled back, stat err = %v", statErr)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("expected only original file in dir after rollback, got %d", len(entries))
	}
}

func TestReplaceWindowsLockContention(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sparrow.exe")
	orig := []byte("original-exe")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}

	u := &Updater{
		GOOS:     "windows",
		ExecPath: target,
		lockFn: func(string) (func(), error) {
			return nil, errors.New("selfupdate: another sparrow update is already in progress")
		},
	}
	err := u.replace([]byte("new-exe"))
	if err == nil {
		t.Fatal("expected lock contention error")
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, orig) {
		t.Errorf("target modified despite lock error: %q", got)
	}
}

func TestReplaceWindowsErrorMessageNoSudo(t *testing.T) {
	missingDir := filepath.Join(t.TempDir(), "nonexistent")
	u := &Updater{
		GOOS:     "windows",
		ExecPath: filepath.Join(missingDir, "sparrow.exe"),
		lockFn:   func(string) (func(), error) { return func() {}, nil },
	}
	err := u.replace([]byte("new-exe"))
	if err == nil {
		t.Fatal("expected error for missing directory")
	}
	if strings.Contains(strings.ToLower(err.Error()), "running with sudo") {
		t.Errorf("Windows error message should not mention sudo: %v", err)
	}
}

func TestReplaceWindowsUpdatesSiblingSpw(t *testing.T) {
	dir := t.TempDir()
	sparrowExe := filepath.Join(dir, "sparrow.exe")
	spwExe := filepath.Join(dir, "spw.exe")
	_ = os.WriteFile(sparrowExe, []byte("old-sparrow"), 0o644)
	_ = os.WriteFile(spwExe, []byte("old-spw"), 0o644)

	u := &Updater{
		GOOS:     "windows",
		ExecPath: sparrowExe,
		lockFn:   func(string) (func(), error) { return func() {}, nil },
	}
	newBin := []byte("new-v2")
	if err := u.replace(newBin); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if got, _ := os.ReadFile(sparrowExe); !bytes.Equal(got, newBin) {
		t.Errorf("sparrow.exe = %q, want %q", got, newBin)
	}
	if got, _ := os.ReadFile(spwExe); !bytes.Equal(got, newBin) {
		t.Errorf("spw.exe = %q, want %q", got, newBin)
	}
}

func TestReplaceWindowsSiblingFailureLeavesPrimaryUntouched(t *testing.T) {
	dir := t.TempDir()
	sparrowExe := filepath.Join(dir, "sparrow.exe")
	spwExe := filepath.Join(dir, "spw.exe")
	_ = os.WriteFile(sparrowExe, []byte("old-sparrow"), 0o644)
	_ = os.WriteFile(spwExe, []byte("old-spw"), 0o644)

	u := &Updater{
		GOOS:     "windows",
		ExecPath: sparrowExe,
		lockFn:   func(string) (func(), error) { return func() {}, nil },
		renameFn: func(oldpath, newpath string) error {
			if oldpath == spwExe {
				return errors.New("spw.exe locked")
			}
			return os.Rename(oldpath, newpath)
		},
	}
	if err := u.replace([]byte("new-v2")); err == nil {
		t.Fatal("expected error when sibling spw.exe is locked")
	}
	if got, _ := os.ReadFile(sparrowExe); string(got) != "old-sparrow" {
		t.Errorf("sparrow.exe modified despite sibling failure: %q", got)
	}
	if got, _ := os.ReadFile(spwExe); string(got) != "old-spw" {
		t.Errorf("spw.exe modified despite failure: %q", got)
	}
}

func TestCleanupOldBinaryFor(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "sparrow.exe")
	oldExe := exe + ".old"
	oldSpw := filepath.Join(dir, "spw.exe.old")
	_ = os.WriteFile(exe, []byte("current"), 0o644)
	_ = os.WriteFile(oldExe, []byte("stale"), 0o644)
	_ = os.WriteFile(oldSpw, []byte("stale-spw"), 0o644)

	CleanupOldBinaryFor(exe)
	// Calling again when absent must be a safe no-op.
	CleanupOldBinaryFor(exe)

	if _, err := os.Stat(exe); err != nil {
		t.Errorf("main binary should remain intact: %v", err)
	}
	if _, err := os.Stat(oldExe); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected %s to be removed, err = %v", oldExe, err)
	}
	if _, err := os.Stat(oldSpw); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected %s to be removed, err = %v", oldSpw, err)
	}
}

func TestApplyEndToEndWindowsZip(t *testing.T) {
	binary := []byte("brand new windows sparrow v0.4.0")
	archive := makeZip(t, "sparrow.exe", binary)
	sum := sha256.Sum256(archive)
	archiveName := "sparrow_0.4.0_Windows_x86_64.zip"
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

	dir := t.TempDir()
	target := filepath.Join(dir, "sparrow.exe")
	_ = os.WriteFile(target, []byte("old"), 0o644)

	u := &Updater{
		HTTPClient:     srv.Client(),
		Repo:           "sparrow-agent/sparrow-agent",
		ReleaseBaseURL: srv.URL,
		GOOS:           "windows",
		GOARCH:         "amd64",
		ExecPath:       target,
		lockFn:         func(string) (func(), error) { return func() {}, nil },
	}
	if err := u.Apply(context.Background(), "v0.4.0", &bytes.Buffer{}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, binary) {
		t.Errorf("target after Apply = %q, want %q", got, binary)
	}
}

func makeZip(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTarGz(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}
