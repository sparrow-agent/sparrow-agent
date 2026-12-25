// This file implements sparrow's binary self-replacement for `sparrow update` (issue
// #466). Given the current build version it discovers the latest release (via
// version.go), downloads the matching goreleaser archive for the running
// GOOS/GOARCH, verifies its SHA256 against the release's checksums.txt, and
// atomically replaces the running executable.
//
// The archive naming mirrors .goreleaser.yaml and install.sh exactly, so this
// stays a single source of truth with the release tooling. Replacement is
// atomic: the new binary is written to a temp file in the target's directory
// and os.Rename'd over the current executable, so a failure mid-download never
// leaves a truncated binary in place.
package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// checksumsFile is the goreleaser checksums artifact name (see .goreleaser.yaml).
const checksumsFile = "checksums.txt"

// Updater performs a self-replacement. Its fields are seams for testing;
// NewUpdater fills them with production defaults.
type Updater struct {
	HTTPClient *http.Client
	// Repo is "owner/name"; ReleaseBaseURL overrides the download host in tests.
	Repo           string
	ReleaseBaseURL string // e.g. https://github.com/sparrow-agent/sparrow-agent/releases/download
	GOOS, GOARCH   string
	// ExecPath is the executable to replace; defaults to os.Executable().
	ExecPath string

	renameFn func(oldpath, newpath string) error
	lockFn   func(execPath string) (func(), error)
}

// Run performs `sparrow update` (self-update sparrow). It discovers the latest
// release, compares it to current, and replaces the running binary when a
// newer release exists. When current is a source build ("dev"), it cannot
// compare and proceeds to install the latest. Returns a process exit code.
func Run(ctx context.Context, current string, out, errOut io.Writer, args ...string) int {
	return runUpdate(ctx, current, out, errOut, args, nil)
}

func runUpdate(ctx context.Context, current string, out, errOut io.Writer, args []string, client *http.Client) int {
	check := len(args) == 1 && args[0] == "--check"
	if len(args) > 0 && !check {
		fmt.Fprintln(errOut, "usage: sparrow update [--check]")
		return 2
	}
	tag, err := LatestTag(ctx, client, Repo)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: failed to check for updates: %v\n", err)
		return 1
	}
	if avail, comparable := UpdateAvailable(current, tag); comparable && !avail {
		fmt.Fprintf(out, "already up to date at %s\n", current)
		return 0
	}
	if check {
		fmt.Fprintf(out, "latest release: %s (current: %s)\n", tag, current)
		return 0
	}
	u, err := NewUpdater()
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", err)
		return 1
	}
	if err := u.Apply(ctx, tag, out); err != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "updated to %s\n", tag)
	return 0
}

// NewUpdater returns an Updater configured for the running process.
func NewUpdater() (*Updater, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("selfupdate: locate executable: %w", err)
	}
	// Resolve symlinks so we replace the real file, not a symlink.
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return &Updater{
		HTTPClient:     &http.Client{Timeout: 60 * time.Second},
		Repo:           Repo,
		ReleaseBaseURL: "https://github.com/" + Repo + "/releases/download",
		GOOS:           runtime.GOOS,
		GOARCH:         runtime.GOARCH,
		ExecPath:       exe,
	}, nil
}

// archiveName builds the goreleaser archive filename for a release version
// (without leading "v") on the updater's platform. It mirrors the
// name_template and format_overrides in .goreleaser.yaml.
func (u *Updater) archiveName(versionNoV string) string {
	osName := map[string]string{"darwin": "Darwin", "linux": "Linux", "windows": "Windows"}[u.GOOS]
	if osName == "" {
		osName = u.GOOS
	}
	arch := map[string]string{"amd64": "x86_64", "386": "i386"}[u.GOARCH]
	if arch == "" {
		arch = u.GOARCH // arm64 and others pass through
	}
	ext := "tar.gz"
	if u.GOOS == "windows" {
		ext = "zip"
	}
	return fmt.Sprintf("sparrow_%s_%s_%s.%s", versionNoV, osName, arch, ext)
}

func (u *Updater) isWindows() bool {
	if u.GOOS != "" {
		return u.GOOS == "windows"
	}
	return runtime.GOOS == "windows"
}

// binaryName is the executable name inside the archive.
func (u *Updater) binaryName() string {
	if u.isWindows() {
		return "sparrow.exe"
	}
	return "sparrow"
}

// Apply downloads the release identified by tag, verifies its checksum, and
// atomically replaces the target executable. tag is like "v0.4.0".
func (u *Updater) Apply(ctx context.Context, tag string, out io.Writer) error {
	if !validTag(tag) {
		return errors.New("selfupdate: invalid release tag")
	}
	versionNoV := strings.TrimPrefix(tag, "v")
	archive := u.archiveName(versionNoV)
	base := fmt.Sprintf("%s/%s", strings.TrimRight(u.ReleaseBaseURL, "/"), tag)

	fmt.Fprintf(out, "downloading %s ...\n", archive)
	archiveBytes, err := u.download(ctx, base+"/"+archive, maxArchiveBytes)
	if err != nil {
		return fmt.Errorf("selfupdate: download archive: %w", err)
	}

	sums, err := u.download(ctx, base+"/"+checksumsFile, maxMetadataBytes)
	if err != nil {
		return fmt.Errorf("selfupdate: download checksums: %w", err)
	}
	want, err := checksumFor(sums, archive)
	if err != nil {
		return err
	}
	got := sha256.Sum256(archiveBytes)
	if !strings.EqualFold(hex.EncodeToString(got[:]), want) {
		return fmt.Errorf("selfupdate: checksum mismatch for %s (archive corrupt or tampered)", archive)
	}

	binary, err := extractBinary(archiveBytes, u.binaryName(), u.isWindows())
	if err != nil {
		return err
	}
	if err := u.replace(binary); err != nil {
		return err
	}
	return nil
}

// download fetches url and returns the full body. A non-200 status is an error.
func (u *Updater) download(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := releaseClient(u.HTTPClient, false).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return readLimited(resp.Body, limit)
}

// replace atomically swaps the target executable with newBin: it writes a temp
// file in the target's directory, sets it executable, and renames it over the
// target. On Windows, running executables cannot be overwritten directly, so
// it acquires a named per-binary lock, moves the existing binary to *.old,
// renames the temp file into place (rolling back on failure), and also updates
// a legacy sibling spw.exe/sparrow.exe if present.
func (u *Updater) replace(newBin []byte) error {
	if u.isWindows() {
		lock := u.lockFn
		if lock == nil {
			lock = acquireUpdateLock
		}
		unlock, err := lock(u.ExecPath)
		if err != nil {
			return err
		}
		defer unlock()
	}

	if u.isWindows() {
		// Replace any legacy sibling (spw.exe/sparrow.exe) before ExecPath so
		// a failure on the sibling leaves the running binary at its old version
		// and a retry does not prematurely report "already up to date".
		if sibling := legacySiblingBinary(u.ExecPath); sibling != "" {
			if _, err := os.Stat(sibling); err == nil {
				if err := u.replaceOne(sibling, newBin); err != nil {
					return err
				}
			}
		}
	}

	return u.replaceOne(u.ExecPath, newBin)
}

func (u *Updater) replaceOne(target string, newBin []byte) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".sparrow-update-*")
	if err != nil {
		if u.isWindows() {
			return fmt.Errorf("selfupdate: cannot write to %s: %w (run from an elevated terminal, or install sparrow to a writable directory such as %%LOCALAPPDATA%%\\Programs\\sparrow)", dir, err)
		}
		return fmt.Errorf("selfupdate: cannot write to %s: %w (try running with sudo, or install sparrow to a writable directory)", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after successful rename

	if _, err := tmp.Write(newBin); err != nil {
		tmp.Close()
		return fmt.Errorf("selfupdate: write new binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("selfupdate: close new binary: %w", err)
	}

	rename := u.renameFn
	if rename == nil {
		rename = os.Rename
	}

	if !u.isWindows() {
		if err := os.Chmod(tmpName, 0o755); err != nil {
			return fmt.Errorf("selfupdate: chmod new binary: %w", err)
		}
		if err := rename(tmpName, target); err != nil {
			return fmt.Errorf("selfupdate: replace %s: %w", target, err)
		}
		return nil
	}

	// Windows rename-then-replace: a running exe cannot be overwritten, but it
	// can be renamed out of the way within the same volume.
	oldPath := target + ".old"
	_ = os.Remove(oldPath)

	movedOld := false
	if err := rename(target, oldPath); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("selfupdate: move old binary %s: %w (close any other running sparrow instances and try again)", target, err)
		}
	} else {
		movedOld = true
	}

	if err := rename(tmpName, target); err != nil {
		if movedOld {
			if rbErr := rename(oldPath, target); rbErr != nil {
				return fmt.Errorf("selfupdate: replace %s: %w (rollback also failed: %v)", target, err, rbErr)
			}
		}
		return fmt.Errorf("selfupdate: replace %s: %w", target, err)
	}

	if movedOld {
		// Best-effort cleanup: on Windows the running exe or AV/EDR may still
		// hold a handle, in which case the next startup cleans it up.
		_ = os.Remove(oldPath)
	}
	return nil
}

// CleanupOldBinary removes leftover *.old binaries left behind by a previous
// Windows self-update. It is a no-op outside Windows (Unix atomic rename never
// creates .old files), and deletion failures (e.g. brief AV/EDR locks) are
// silently ignored.
func CleanupOldBinary() {
	if runtime.GOOS != "windows" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	CleanupOldBinaryFor(exe)
}

// CleanupOldBinaryFor removes execPath+".old" (and any legacy sibling *.old
// in the same directory) on a best-effort basis, never failing or logging.
func CleanupOldBinaryFor(execPath string) {
	if execPath == "" {
		return
	}
	_ = os.Remove(execPath + ".old")
	if sibling := legacySiblingBinary(execPath); sibling != "" {
		_ = os.Remove(sibling + ".old")
	}
}

func legacySiblingBinary(execPath string) string {
	base := filepath.Base(execPath)
	dir := filepath.Dir(execPath)
	switch {
	case strings.EqualFold(base, "sparrow.exe"):
		return filepath.Join(dir, "spw.exe")
	case strings.EqualFold(base, "spw.exe"):
		return filepath.Join(dir, "sparrow.exe")
	default:
		return ""
	}
}

// checksumFor finds the hex SHA256 for archive in a goreleaser checksums.txt
// body (lines of "<hex>  <filename>").
func checksumFor(sums []byte, archive string) (string, error) {
	var found string
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && fields[1] == archive {
			if found != "" {
				return "", errors.New("selfupdate: ambiguous checksum")
			}
			found = fields[0]
		}
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("selfupdate: read checksums: %w", err)
	}
	if found != "" {
		return found, nil
	}
	return "", fmt.Errorf("selfupdate: %s not found in checksums.txt", archive)
}

// extractBinary pulls the named binary out of an archive (tar.gz, or zip when
// isZip). It returns the binary bytes.
func extractBinary(archive []byte, name string, isZip bool) ([]byte, error) {
	if isZip {
		return extractFromZip(archive, name)
	}
	return extractFromTarGz(archive, name)
}

func extractFromTarGz(archive []byte, name string) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, fmt.Errorf("selfupdate: gzip reader: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(io.LimitReader(gz, 2*maxBinaryBytes))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("selfupdate: read tar: %w", err)
		}
		if filepath.Base(hdr.Name) == name && hdr.Typeflag == tar.TypeReg {
			return readBinary(tr, hdr.Size)
		}
	}
	return nil, fmt.Errorf("selfupdate: %s not found in archive", name)
}

func extractFromZip(archive []byte, name string) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, fmt.Errorf("selfupdate: zip reader: %w", err)
	}
	for _, f := range zr.File {
		if filepath.Base(f.Name) == name && f.Mode().IsRegular() {
			rc, err := f.Open()
			if err != nil {
				return nil, fmt.Errorf("selfupdate: open %s in zip: %w", name, err)
			}
			defer rc.Close()
			return readBinary(rc, int64(f.UncompressedSize64))
		}
	}
	return nil, fmt.Errorf("selfupdate: %s not found in archive", name)
}
