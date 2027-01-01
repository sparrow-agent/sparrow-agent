// Package workspace implements immutable repository baselines, candidate git
// worktrees, complete PatchSets, conflict-checked journaled patch application
// with crash recovery, and workspace-scoped background job ownership.
//
// It isolates tool working directories; it is NOT an OS-level permission
// sandbox (shell commands using absolute paths can still reach outside paths).
package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const defaultMaxUntrackedBytes = 16 * 1024 * 1024

type FileKind string

const (
	KindFile    FileKind = "file"
	KindSymlink FileKind = "symlink"
)

type FileState struct {
	RelPath    string      `json:"rel_path"`
	Kind       FileKind    `json:"kind"`
	Mode       os.FileMode `json:"mode"`
	Digest     string      `json:"digest"`
	LinkTarget string      `json:"link_target,omitempty"`
	Size       int64       `json:"size"`
	Binary     bool        `json:"binary"`
	Content    []byte      `json:"-"`
	Deleted    bool        `json:"deleted,omitempty"`
}

// Baseline is an immutable snapshot of BaseCommit plus dirty tracked/index and
// selected untracked working-tree state. All candidates derive from it.
type Baseline struct {
	ID         string               `json:"id"`
	RepoRoot   string               `json:"repo_root"`
	BaseCommit string               `json:"base_commit"`
	CreatedAt  time.Time            `json:"created_at"`
	Files      map[string]FileState `json:"files"`
	// CleanModes is immutable and deliberately separate from Files: adding
	// clean paths to Files would make every diff read their contents.
	CleanModes map[string]os.FileMode `json:"clean_modes,omitempty"`
	Skipped    []string               `json:"skipped,omitempty"`
}

type BaselineOptions struct {
	MaxUntrackedBytes int64
	ExtraExcludeDirs  []string
}

var defaultExcludedDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"target":       true,
	".venv":        true,
}

// isExcludedUntrackedRel filters untracked secret-looking or bulky cache paths.
// Already-tracked dirty files are NEVER filtered by secret file naming because
// the checked-out worktree must match the user's working tree baseline.
func isExcludedUntrackedRel(rel string, extraDirs []string) bool {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for _, p := range parts[:len(parts)-1] {
		if defaultExcludedDirs[p] || containsString(extraDirs, p) {
			return true
		}
	}
	base := parts[len(parts)-1]
	return base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key")
}

// isExcludedStatusPath returns true only for VCS internals and explicit extra
// excluded directories (used for candidate diff touched-path filtering).
func isExcludedStatusPath(rel string) bool {
	for _, p := range strings.Split(filepath.ToSlash(rel), "/") {
		if p == ".git" {
			return true
		}
	}
	return false
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// CommitBaseline resolves a revision once and deliberately omits the current
// working tree overlay. A ref cannot be interpreted as a git option.
func CommitBaseline(ctx context.Context, cwd, ref string) (*Baseline, error) {
	root, err := gitOutput(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	root = strings.TrimSpace(root)
	commit, err := gitOutput(ctx, root, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("resolve verification base %q: %w", ref, err)
	}
	b := &Baseline{RepoRoot: root, BaseCommit: strings.TrimSpace(commit), CreatedAt: time.Now().UTC()}
	b.ID = computeBaselineID(b)
	return b, nil
}

// FirstParentRange returns the integration history including both endpoints.
func FirstParentRange(ctx context.Context, base, target *Baseline) ([]string, error) {
	history, err := gitOutput(ctx, base.RepoRoot, "rev-list", "--first-parent", "--reverse", base.BaseCommit+".."+target.BaseCommit, "--")
	if err != nil {
		return nil, err
	}
	commits := strings.Fields(history)
	if len(commits) > 0 {
		parent, err := gitOutput(ctx, base.RepoRoot, "rev-parse", "--verify", commits[0]+"^1")
		if err == nil && strings.TrimSpace(parent) == base.BaseCommit {
			return append([]string{base.BaseCommit}, commits...), nil
		}
	}
	return nil, fmt.Errorf("base must be an earlier commit on the target's first-parent history")
}

// CommitSubject returns the subject line of a baseline commit.
func CommitSubject(ctx context.Context, b *Baseline) (string, error) {
	subject, err := gitOutput(ctx, b.RepoRoot, "show", "-s", "--format=%s", b.BaseCommit, "--")
	return strings.TrimSpace(subject), err
}

// ChangedPaths compares two resolved commits, treating renames as remove+add.
func ChangedPaths(ctx context.Context, base, target *Baseline) ([]string, error) {
	raw, err := gitOutputBytes(ctx, base.RepoRoot, "diff", "--no-ext-diff", "--no-renames", "--name-only", "-z", base.BaseCommit, target.BaseCommit, "--")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, part := range bytes.Split(raw, []byte{0}) {
		if len(part) > 0 {
			paths = append(paths, string(part))
		}
	}
	return paths, nil
}

// ProjectFiles lists tracked and non-ignored files relative to cwd.
func ProjectFiles(ctx context.Context, cwd string) ([]string, error) {
	raw, err := gitOutputBytes(ctx, cwd, "ls-files", "--cached", "--others", "--exclude-standard", "-z", "--", ".")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, part := range bytes.Split(raw, []byte{0}) {
		if len(part) > 0 && !isExcludedRel(string(part), nil) {
			names = append(names, string(part))
		}
	}
	return names, nil
}

// isExcludedRel filters VCS internals and bulky dependency/cache directories.
func isExcludedRel(rel string, extraDirs []string) bool {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, p := range parts {
		if p == ".git" || (i < len(parts)-1 && (defaultExcludedDirs[p] || containsString(extraDirs, p))) {
			return true
		}
	}
	return false
}

// CaptureBaseline snapshots the repository's HEAD plus staged, unstaged and
// non-ignored untracked changes without hashing clean tracked files.
func CaptureBaseline(ctx context.Context, repoRoot string, opts BaselineOptions) (*Baseline, error) {
	top, err := gitOutput(ctx, repoRoot, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("workspace: not a git repository (%s): %w", repoRoot, err)
	}
	top = strings.TrimSpace(top)
	head, err := gitOutput(ctx, top, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("workspace: resolve HEAD (repository needs at least one commit): %w", err)
	}
	maxBytes := opts.MaxUntrackedBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxUntrackedBytes
	}
	b := &Baseline{
		RepoRoot:   top,
		BaseCommit: strings.TrimSpace(head),
		CreatedAt:  time.Now().UTC(),
		Files:      make(map[string]FileState),
	}

	rawStatus, err := gitOutputBytes(ctx, top, "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return nil, fmt.Errorf("workspace: git status: %w", err)
	}
	entries := bytes.Split(rawStatus, []byte{0})
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if len(e) < 4 {
			continue
		}
		xy := string(e[:2])
		relSlash := filepath.ToSlash(string(e[3:]))
		isUntracked := xy == "??"
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			if i+1 < len(entries) {
				orig := filepath.ToSlash(string(entries[i+1]))
				i++
				if orig != "" {
					if isUntracked {
						continue
					}
					b.Files[orig] = FileState{RelPath: orig, Deleted: true}
				}
			}
		}
		if isExcludedStatusPath(relSlash) {
			continue
		}
		abs := filepath.Join(top, filepath.FromSlash(relSlash))
		st, lerr := os.Lstat(abs)
		if errors.Is(lerr, os.ErrNotExist) {
			b.Files[relSlash] = FileState{RelPath: relSlash, Deleted: true}
			continue
		}
		if lerr != nil {
			return nil, fmt.Errorf("workspace: lstat %s: %w", relSlash, lerr)
		}
		if st.IsDir() {
			continue
		}
		if isUntracked && (isExcludedUntrackedRel(relSlash, opts.ExtraExcludeDirs) || st.Size() > maxBytes) {
			b.Skipped = append(b.Skipped, relSlash)
			continue
		}
		fs, ferr := readFileState(relSlash, abs, st)
		if ferr != nil {
			return nil, ferr
		}
		b.Files[relSlash] = fs
	}
	if runtime.GOOS != "windows" {
		if err := b.captureCleanModes(ctx); err != nil {
			return nil, fmt.Errorf("workspace: capture tracked permissions: %w", err)
		}
	}
	sort.Strings(b.Skipped)
	b.ID = computeBaselineID(b)
	return b, nil
}

// Git records the executable bit only. Freeze actual permissions at the
// same boundary as dirty files, never by looking at the original during apply.
func (b *Baseline) captureCleanModes(ctx context.Context) error {
	raw, err := gitOutputBytes(ctx, b.RepoRoot, "ls-files", "--cached", "-z")
	if err != nil {
		return err
	}
	b.CleanModes = make(map[string]os.FileMode, bytes.Count(raw, []byte{0}))
	for name := range bytes.SplitSeq(raw, []byte{0}) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(name) == 0 {
			continue
		}
		rel := string(name)
		if _, dirty := b.Files[rel]; dirty {
			continue
		}
		st, err := os.Lstat(filepath.Join(b.RepoRoot, rel))
		if errors.Is(err, os.ErrNotExist) {
			continue // sparse checkout
		}
		if err != nil {
			return err
		}
		if st.Mode().IsRegular() {
			b.CleanModes[rel] = st.Mode().Perm()
		}
	}
	return nil
}

func readFileState(rel, abs string, st os.FileInfo) (FileState, error) {
	if st.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(abs)
		if err != nil {
			return FileState{}, fmt.Errorf("workspace: readlink %s: %w", rel, err)
		}
		sum := sha256.Sum256([]byte("symlink:" + target))
		return FileState{
			RelPath: rel, Kind: KindSymlink, Mode: 0o777,
			Digest: hex.EncodeToString(sum[:]), LinkTarget: target, Size: int64(len(target)),
		}, nil
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return FileState{}, fmt.Errorf("workspace: read %s: %w", rel, err)
	}
	sum := sha256.Sum256(data)
	return FileState{
		RelPath: rel, Kind: KindFile, Mode: st.Mode().Perm(),
		Digest: hex.EncodeToString(sum[:]), Size: int64(len(data)),
		Binary: isBinaryBytes(data), Content: data,
	}, nil
}

func isBinaryBytes(data []byte) bool {
	sample := data
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	return bytes.IndexByte(sample, 0) >= 0
}

func computeBaselineID(b *Baseline) string {
	h := sha256.New()
	_, _ = io.WriteString(h, b.BaseCommit)
	keys := make([]string, 0, len(b.Files))
	for k := range b.Files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		f := b.Files[k]
		if f.Deleted {
			_, _ = fmt.Fprintf(h, "\nD:%s", k)
			continue
		}
		_, _ = fmt.Fprintf(h, "\n%s:%s:%o:%s", f.Kind, k, f.Mode, f.Digest)
	}
	keys = make([]string, 0, len(b.CleanModes))
	for path := range b.CleanModes {
		keys = append(keys, path)
	}
	sort.Strings(keys)
	for _, path := range keys {
		fmt.Fprintf(h, "\nM:%q:%o", path, b.CleanModes[path])
	}
	return "base-" + hex.EncodeToString(h.Sum(nil))[:12]
}

// applyBaselineOverlay overlays the baseline's dirty/untracked state onto a
// fresh checkout, handling file<->directory transitions and exact modes.
// ApplyBaselineOverlay applies an immutable baseline's dirty-tracked, selected
// untracked, deleted and mode/symlink state onto dstDir (used by swarm worker
// worktrees so workers start from the same frozen baseline as the session).
func ApplyBaselineOverlay(b *Baseline, dstDir string) error {
	return applyBaselineOverlay(b, dstDir)
}

// WithFiles returns a distinct snapshot without changing the original dirty
// overlay. Verification uses it to replay a test on the pre-fix code.
func (b *Baseline) WithFiles(files []FileChange) (*Baseline, error) {
	if len(files) == 0 {
		return b, nil
	}
	overlay := *b
	overlay.Files = maps.Clone(b.Files)
	if overlay.Files == nil {
		overlay.Files = map[string]FileState{}
	}
	for _, ch := range files {
		rel := filepath.FromSlash(ch.Path)
		if !filepath.IsLocal(rel) || filepath.Clean(rel) != rel || isExcludedRel(ch.Path, nil) || ch.AfterKind != KindFile || ch.Binary || !ch.AfterMode.IsRegular() {
			return nil, fmt.Errorf("invalid overlay file %q", ch.Path)
		}
		data := bytes.Clone(ch.AfterBytes)
		sum := sha256.Sum256(data)
		overlay.Files[ch.Path] = FileState{RelPath: ch.Path, Kind: KindFile, Mode: ch.AfterMode.Perm(), Digest: hex.EncodeToString(sum[:]), Size: int64(len(data)), Content: data}
	}
	overlay.ID = computeBaselineID(&overlay)
	return &overlay, nil
}

func applyBaselineOverlay(b *Baseline, dstDir string) error {
	if len(b.CleanModes) > 0 {
		if err := b.restoreCleanModes(dstDir); err != nil {
			return fmt.Errorf("workspace: restore tracked permissions: %w", err)
		}
	}
	keys := make([]string, 0, len(b.Files))
	for k := range b.Files {
		if _, err := cleanRelPath(k); err != nil {
			return fmt.Errorf("workspace: invalid baseline path: %w", err)
		}
		keys = append(keys, k)
	}
	// Deletes deepest-first so nested files clear before parent dirs/files.
	deleted := make([]string, 0)
	for _, k := range keys {
		if b.Files[k].Deleted {
			deleted = append(deleted, k)
		}
	}
	sort.Slice(deleted, func(i, j int) bool { return len(deleted[i]) > len(deleted[j]) })
	for _, k := range deleted {
		dst := filepath.Join(dstDir, filepath.FromSlash(k))
		if err := os.RemoveAll(dst); err != nil {
			return fmt.Errorf("workspace: overlay delete %s: %w", k, err)
		}
	}

	for _, k := range keys {
		f := b.Files[k]
		if f.Deleted {
			continue
		}
		dst := filepath.Join(dstDir, filepath.FromSlash(k))
		// Ensure parent directory chain is not blocked by a file.
		if err := ensureDirChain(dstDir, filepath.Dir(dst)); err != nil {
			return fmt.Errorf("workspace: overlay parent %s: %w", k, err)
		}
		if st, err := os.Lstat(dst); err == nil {
			if f.Kind != KindFile || st.IsDir() {
				if err := os.RemoveAll(dst); err != nil {
					return fmt.Errorf("workspace: overlay replace %s: %w", k, err)
				}
			}
		}
		if f.Kind == KindSymlink {
			if err := os.Symlink(f.LinkTarget, dst); err != nil {
				return fmt.Errorf("workspace: overlay symlink %s: %w", k, err)
			}
			continue
		}
		if err := writeRegularAtomic(dst, f.Content, f.Mode); err != nil {
			return fmt.Errorf("workspace: overlay write %s: %w", k, err)
		}
	}
	return nil
}

// Apply only to regular files in the fresh checkout. Even a default
// source mode can differ from checkout permissions under a restrictive umask.
func (b *Baseline) restoreCleanModes(dst string) error {
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()
	for path, mode := range b.CleanModes {
		st, err := root.Lstat(path)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("expected regular file at %q", path)
		}
		if st.Mode().Perm() != mode {
			if err := root.Chmod(path, mode); err != nil {
				return err
			}
		}
	}
	return nil
}

// ensureDirChain creates dirs under root, removing regular files/symlinks that
// would block directory creation inside the disposable candidate worktree.
func ensureDirChain(root, dir string) error {
	rel, err := filepath.Rel(root, dir)
	if err != nil || (rel != "." && strings.HasPrefix(rel, "..")) {
		return fmt.Errorf("path escapes root: %s", dir)
	}
	if rel == "." || rel == "" {
		return nil
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(cur, 0o755); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !st.IsDir() {
			if err := os.RemoveAll(cur); err != nil {
				return err
			}
			if err := os.Mkdir(cur, 0o755); err != nil {
				return err
			}
		}
	}
	return nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	b, err := gitOutputBytes(ctx, dir, args...)
	return string(b), err
}

func gitOutputBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

// IgnoredWarning lists a bounded sample without reading file contents. Skip
// dependency trees in Git itself so large installs never fill the output.
func IgnoredWarning(ctx context.Context, dir string) (string, error) {
	raw, err := gitOutputBytes(ctx, dir, "ls-files", "--others", "--ignored", "--exclude-standard", "-z", "--", ":(exclude,glob)**/node_modules/**", ":(exclude,glob)**/.venv/**")
	if err != nil {
		return "", err
	}
	var names []string
	count := 0
	for len(raw) > 0 {
		name, rest, _ := bytes.Cut(raw, []byte{0})
		raw = rest
		if len(name) == 0 {
			continue
		}
		count++
		if count <= 20 {
			names = append(names, fmt.Sprintf("%q", name))
		}
	}
	if count == 0 {
		return "", nil
	}
	if count > len(names) {
		names = append(names, "...")
	}
	return fmt.Sprintf("WARNING: %d ignored file(s) excluded from patch/bundle and deleted on candidate cleanup: %s", count, strings.Join(names, ", ")), nil
}
