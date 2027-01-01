package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type ChangeKind string

const (
	ChangeAdd        ChangeKind = "add"
	ChangeModify     ChangeKind = "modify"
	ChangeDelete     ChangeKind = "delete"
	ChangeRename     ChangeKind = "rename"
	ChangeModeChange ChangeKind = "mode_change"
	ChangeSymlink    ChangeKind = "symlink"
	ChangeTypeChange ChangeKind = "type_change"
)

// FileChange captures one path's exact before/after state. BeforeBytes and
// AfterBytes are held in memory and in patch bundles; journal durability uses
// on-disk pre-image backup blobs (BeforeBackup) so crash recovery never loses
// them.
type FileChange struct {
	Kind         ChangeKind  `json:"kind"`
	Path         string      `json:"path"`
	OldPath      string      `json:"old_path,omitempty"`
	Binary       bool        `json:"binary,omitempty"`
	BeforeKind   FileKind    `json:"before_kind,omitempty"`
	AfterKind    FileKind    `json:"after_kind,omitempty"`
	BeforeMode   os.FileMode `json:"before_mode,omitempty"`
	AfterMode    os.FileMode `json:"after_mode,omitempty"`
	BeforeDig    string      `json:"before_digest,omitempty"`
	AfterDig     string      `json:"after_digest,omitempty"`
	BeforeLink   string      `json:"before_link,omitempty"`
	AfterLink    string      `json:"after_link,omitempty"`
	BeforeBackup string      `json:"before_backup,omitempty"`
	BeforeBytes  []byte      `json:"-"`
	AfterBytes   []byte      `json:"-"`
}

type PatchSet struct {
	BaselineID  string       `json:"baseline_id"`
	CandidateID string       `json:"candidate_id"`
	Changes     []FileChange `json:"changes"`
}

func (p *PatchSet) Digest() string {
	if p == nil {
		return ""
	}
	h := sha256.New()
	_, _ = io.WriteString(h, p.BaselineID+"\n"+p.CandidateID+"\n")
	sorted := append([]FileChange(nil), p.Changes...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Path != sorted[j].Path {
			return sorted[i].Path < sorted[j].Path
		}
		return sorted[i].Kind < sorted[j].Kind
	})
	for _, c := range sorted {
		_, _ = fmt.Fprintf(h, "%s:%s:%s:%s:%o:%s:%o:%s:%s\n",
			c.Kind, c.OldPath, c.Path, c.BeforeKind, c.BeforeMode, c.BeforeDig, c.AfterMode, c.AfterDig, c.AfterLink)
	}
	return "patch-" + hex.EncodeToString(h.Sum(nil))[:16]
}

func (p *PatchSet) IsEmpty() bool { return p == nil || len(p.Changes) == 0 }

// cleanRelPath validates a relative repo path with no traversal components.
func cleanRelPath(rel string) (string, error) {
	if strings.ContainsRune(rel, 0) || strings.TrimSpace(rel) == "" {
		return "", fmt.Errorf("empty or NUL path")
	}
	slash := filepath.ToSlash(rel)
	if strings.HasPrefix(slash, "/") || strings.HasPrefix(slash, "\\") || (len(slash) >= 2 && slash[1] == ':') {
		return "", fmt.Errorf("absolute path not allowed: %q", rel)
	}
	clean := filepath.Clean(filepath.FromSlash(slash))
	back := filepath.ToSlash(clean)
	if back == ".." || strings.HasPrefix(back, "../") || back == "." {
		return "", fmt.Errorf("unsafe relative path %q", rel)
	}
	return clean, nil
}

// ensureWithinTarget resolves the nearest existing ancestor's symlinks and
// verifies it stays inside the resolved target root (defends parent symlinks).
func ensureWithinTarget(root, abs string) error {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot = filepath.Clean(root)
	}
	probe := abs
	for {
		st, lerr := os.Lstat(probe)
		if lerr == nil {
			// Final-component symlinks are replaced/unlinked via Lstat semantics
			// (never written through); verify their parent directory instead.
			// Ancestor symlinks (probe != abs) must be resolved and contained.
			if probe == abs && st.Mode()&os.ModeSymlink != 0 {
				parentReal, err := filepath.EvalSymlinks(filepath.Dir(probe))
				if err != nil {
					return fmt.Errorf("resolve parent %s: %w", filepath.Dir(probe), err)
				}
				if parentReal != realRoot && !strings.HasPrefix(parentReal, realRoot+string(filepath.Separator)) {
					return fmt.Errorf("path escapes target root: %s", abs)
				}
				return nil
			}
			resolved, rerr := filepath.EvalSymlinks(probe)
			if rerr != nil {
				return fmt.Errorf("resolve path %s: %w", probe, rerr)
			}
			if resolved != realRoot && !strings.HasPrefix(resolved, realRoot+string(filepath.Separator)) {
				return fmt.Errorf("path escapes target root through symlink: %s", abs)
			}
			return nil
		}
		if !errors.Is(lerr, os.ErrNotExist) {
			return lerr
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return fmt.Errorf("cannot resolve ancestor of %s", abs)
		}
		probe = parent
	}
}

func safeTargetAbs(root, rel string) (string, error) {
	clean, err := cleanRelPath(rel)
	if err != nil {
		return "", err
	}
	abs := filepath.Join(root, clean)
	if err := ensureWithinTarget(root, abs); err != nil {
		return "", err
	}
	return abs, nil
}

// DiffFromCommit includes paths committed between base and HEAD as well as
// staged, unstaged and untracked worktree changes relative to base.
func DiffFromCommit(ctx context.Context, base, current *Baseline) (*PatchSet, error) {
	return DiffAgainstBaseline(ctx, base, current.RepoRoot, current.ID)
}

// DiffAgainstBaseline computes Candidate - Baseline (never Candidate - HEAD).
func DiffAgainstBaseline(ctx context.Context, baseline *Baseline, candidateDir, candidateID string) (*PatchSet, error) {
	if baseline == nil {
		return nil, errors.New("workspace: nil baseline")
	}
	touched := make(map[string]bool)
	for rel := range baseline.Files {
		touched[rel] = true
	}
	// Status is relative to the candidate HEAD. Include both sides of
	// committed moves, then read the final working copy for each path.
	committed, err := gitOutputBytes(ctx, candidateDir, "diff", "--name-only", "--no-renames", "-z", baseline.BaseCommit, "HEAD", "--")
	if err != nil {
		return nil, fmt.Errorf("workspace: diff candidate commits: %w", err)
	}
	for _, name := range bytes.Split(committed, []byte{0}) {
		if rel := filepath.ToSlash(string(name)); rel != "" && !isExcludedStatusPath(rel) {
			touched[rel] = true
		}
	}
	rawStatus, err := gitOutputBytes(ctx, candidateDir, "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return nil, fmt.Errorf("workspace: candidate git status: %w", err)
	}
	entries := bytes.Split(rawStatus, []byte{0})
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if len(e) < 4 {
			continue
		}
		xy := string(e[:2])
		rel := filepath.ToSlash(string(e[3:]))
		if (xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C') && i+1 < len(entries) {
			orig := filepath.ToSlash(string(entries[i+1]))
			i++
			if orig != "" && !isExcludedStatusPath(orig) {
				touched[orig] = true
			}
		}
		if !isExcludedStatusPath(rel) {
			touched[rel] = true
		}
	}

	paths := make([]string, 0, len(touched))
	for p := range touched {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var added, deleted []FileChange
	var others []FileChange
	for _, rel := range paths {
		if _, err := cleanRelPath(rel); err != nil {
			continue
		}
		before, beforeExists, err := stateFromBaseline(ctx, baseline, rel)
		if err != nil {
			return nil, err
		}
		after, afterExists, err := stateFromDisk(candidateDir, rel)
		if err != nil {
			return nil, err
		}
		switch {
		case !beforeExists && !afterExists:
			continue
		case !beforeExists && afterExists:
			kind := ChangeAdd
			if after.Kind == KindSymlink {
				kind = ChangeSymlink
			}
			added = append(added, FileChange{
				Kind: kind, Path: rel, Binary: after.Binary, AfterKind: after.Kind,
				AfterMode: after.Mode, AfterDig: after.Digest, AfterLink: after.LinkTarget, AfterBytes: after.Content,
			})
		case beforeExists && !afterExists:
			deleted = append(deleted, FileChange{
				Kind: ChangeDelete, Path: rel, Binary: before.Binary, BeforeKind: before.Kind,
				BeforeMode: before.Mode, BeforeDig: before.Digest, BeforeLink: before.LinkTarget, BeforeBytes: before.Content,
			})
		default:
			if before.Kind == after.Kind && before.Digest == after.Digest && before.Mode == after.Mode {
				continue
			}
			kind := ChangeModify
			switch {
			case before.Kind != after.Kind:
				kind = ChangeTypeChange
			case after.Kind == KindSymlink:
				kind = ChangeSymlink
			case before.Digest == after.Digest && before.Mode != after.Mode:
				kind = ChangeModeChange
			}
			others = append(others, FileChange{
				Kind: kind, Path: rel, Binary: before.Binary || after.Binary,
				BeforeKind: before.Kind, AfterKind: after.Kind,
				BeforeMode: before.Mode, AfterMode: after.Mode,
				BeforeDig: before.Digest, AfterDig: after.Digest,
				BeforeLink: before.LinkTarget, AfterLink: after.LinkTarget,
				BeforeBytes: before.Content, AfterBytes: after.Content,
			})
		}
	}

	// Pair pure Delete+Add of identical content into Rename entries.
	delByDig := map[string][]int{}
	for i, d := range deleted {
		if d.BeforeKind == KindFile && d.BeforeDig != "" {
			delByDig[d.BeforeDig] = append(delByDig[d.BeforeDig], i)
		}
	}
	usedDel := map[int]bool{}
	var changes []FileChange
	changes = append(changes, others...)
	for _, a := range added {
		if a.AfterKind == KindFile {
			if idxs := delByDig[a.AfterDig]; len(idxs) > 0 {
				di := idxs[0]
				delByDig[a.AfterDig] = idxs[1:]
				usedDel[di] = true
				d := deleted[di]
				changes = append(changes, FileChange{
					Kind: ChangeRename, OldPath: d.Path, Path: a.Path, Binary: a.Binary,
					BeforeKind: d.BeforeKind, AfterKind: a.AfterKind,
					BeforeMode: d.BeforeMode, AfterMode: a.AfterMode,
					BeforeDig: d.BeforeDig, AfterDig: a.AfterDig,
					BeforeBytes: d.BeforeBytes, AfterBytes: a.AfterBytes,
				})
				continue
			}
		}
		changes = append(changes, a)
	}
	for i, d := range deleted {
		if !usedDel[i] {
			changes = append(changes, d)
		}
	}
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].Path != changes[j].Path {
			return changes[i].Path < changes[j].Path
		}
		return changes[i].Kind < changes[j].Kind
	})
	return &PatchSet{BaselineID: baseline.ID, CandidateID: candidateID, Changes: changes}, nil
}

func stateFromBaseline(ctx context.Context, b *Baseline, rel string) (FileState, bool, error) {
	if f, ok := b.Files[rel]; ok {
		if f.Deleted {
			return FileState{}, false, nil
		}
		return f, true, nil
	}
	lsOut, err := gitOutput(ctx, b.RepoRoot, "--literal-pathspecs", "ls-tree", b.BaseCommit, "--", rel)
	if err != nil {
		return FileState{}, false, err
	}
	lsOut = strings.TrimSpace(lsOut)
	if lsOut == "" {
		return FileState{}, false, nil
	}
	fields := strings.Fields(lsOut)
	if len(fields) < 3 {
		return FileState{}, false, nil
	}
	gitMode := fields[0]
	data, err := gitOutputBytes(ctx, b.RepoRoot, "show", b.BaseCommit+":"+rel)
	if err != nil {
		return FileState{}, false, err
	}
	if gitMode == "120000" {
		target := string(data)
		sum := sha256.Sum256([]byte("symlink:" + target))
		return FileState{RelPath: rel, Kind: KindSymlink, Mode: 0o777, Digest: hex.EncodeToString(sum[:]), LinkTarget: target, Size: int64(len(target))}, true, nil
	}
	perm := os.FileMode(0o644)
	if captured, ok := b.CleanModes[rel]; ok {
		perm = captured
	} else if gitMode == "100755" {
		perm = 0o755
	}
	sum := sha256.Sum256(data)
	return FileState{RelPath: rel, Kind: KindFile, Mode: perm, Digest: hex.EncodeToString(sum[:]), Size: int64(len(data)), Binary: isBinaryBytes(data), Content: data}, true, nil
}

func stateFromDisk(root, rel string) (FileState, bool, error) {
	abs, err := safeTargetAbs(root, rel)
	if err != nil {
		return FileState{}, false, err
	}
	st, err := os.Lstat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return FileState{}, false, nil
	}
	if err != nil {
		return FileState{}, false, err
	}
	if st.IsDir() {
		return FileState{}, false, nil
	}
	fs, err := readFileState(rel, abs, st)
	if err != nil {
		return FileState{}, false, err
	}
	return fs, true, nil
}

// SavePatchBundle writes a lossless JSON bundle (replay with `sparrow workspace
// apply <bundle.json>`) plus a human-readable .patch preview
// into dir (0700, files 0600) and returns the JSON bundle path.
func SavePatchBundle(dir string, ps *PatchSet) (string, error) {
	if ps == nil {
		return "", errors.New("workspace: nil patch set")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	base := fmt.Sprintf("%s-%s-%s", time.Now().UTC().Format("20060102T150405.000000000Z"), safeSegmentName(ps.BaselineID), safeSegmentName(ps.CandidateID))
	jsonPath := filepath.Join(dir, base+".json")
	raw := marshalPatchBundleJSON(ps)
	if err := writeFileAtomic(jsonPath, raw, 0o600); err != nil {
		return "", err
	}
	_ = writeFileAtomic(filepath.Join(dir, base+".patch"), []byte(FormatPatch(ps)), 0o600)
	return jsonPath, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".sparrow-ws-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func safeSegmentName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
		if b.Len() >= 32 {
			break
		}
	}
	if b.Len() == 0 {
		return "id"
	}
	return b.String()
}
