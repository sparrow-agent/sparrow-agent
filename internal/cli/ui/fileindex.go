package ui

import (
	"bufio"
	"bytes"
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	defaultMaxFileIndexEntries = 10000
	defaultFuzzyFileLimit      = 50
	gitListTimeout             = 3 * time.Second
)

// FileEntry represents a workspace file or directory candidate for @ completion.
// Path uses forward slashes relative to workspace root; directories end with "/".
type FileEntry struct {
	Path  string
	IsDir bool
}

var defaultIgnoredDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	".hg":          true,
	".svn":         true,
	"dist":         true,
	"build":        true,
	".next":        true,
	".cache":       true,
	"__pycache__":  true,
	".venv":        true,
	"target":       true,
}

// ListWorkspaceFiles indexes files and directories under root (or CWD if empty),
// preferring `git ls-files` for speed and full .gitignore fidelity and falling
// back to a .gitignore-aware WalkDir for non-git directories.
func ListWorkspaceFiles(ctx context.Context, root string, maxEntries int) ([]FileEntry, error) {
	if root == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		root = wd
	}
	if maxEntries <= 0 {
		maxEntries = defaultMaxFileIndexEntries
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if entries, ok := listFilesViaGit(ctx, root, maxEntries); ok {
		return entries, nil
	}
	return listFilesViaWalk(ctx, root, maxEntries)
}

func listFilesViaGit(ctx context.Context, root string, maxEntries int) ([]FileEntry, bool) {
	gitCtx, cancel := context.WithTimeout(ctx, gitListTimeout)
	defer cancel()

	cmd := exec.CommandContext(gitCtx, "git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}

	dirSet := make(map[string]bool)
	fileSet := make(map[string]bool)
	entries := make([]FileEntry, 0, 256)

	for _, raw := range bytes.Split(out, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		rel := filepath.ToSlash(string(raw))
		rel = strings.TrimPrefix(rel, "./")
		if rel == "" || fileSet[rel] {
			continue
		}
		fileSet[rel] = true
		if len(entries) < maxEntries {
			entries = append(entries, FileEntry{Path: rel, IsDir: false})
		}
		for dir := pathDirSlash(rel); dir != ""; dir = pathDirSlash(strings.TrimSuffix(dir, "/")) {
			if !dirSet[dir] {
				dirSet[dir] = true
			}
		}
		if len(entries) >= maxEntries {
			break
		}
	}

	dirs := make([]string, 0, len(dirSet))
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	for _, d := range dirs {
		if len(entries) >= maxEntries {
			break
		}
		entries = append(entries, FileEntry{Path: d, IsDir: true})
	}

	sortFileEntries(entries)
	return entries, true
}

func pathDirSlash(p string) string {
	idx := strings.LastIndexByte(p, '/')
	if idx <= 0 {
		return ""
	}
	return p[:idx+1]
}

func listFilesViaWalk(ctx context.Context, root string, maxEntries int) ([]FileEntry, error) {
	gi := loadWorkspaceGitignore(root)
	var entries []FileEntry

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		isDir := d.IsDir()
		if isDir && defaultIgnoredDirs[d.Name()] {
			return filepath.SkipDir
		}
		if gi.ignored(rel, isDir) {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}
		if isDir {
			entries = append(entries, FileEntry{Path: rel + "/", IsDir: true})
		} else {
			entries = append(entries, FileEntry{Path: rel, IsDir: false})
		}
		if len(entries) >= maxEntries {
			return fs.SkipAll
		}
		return nil
	})
	if err != nil && err != fs.SkipAll {
		return nil, err
	}
	sortFileEntries(entries)
	return entries, nil
}

func sortFileEntries(entries []FileEntry) {
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Path < entries[j].Path
	})
}

// FuzzyMatchFiles ranks entries against query (case-insensitive subsequence match)
// and returns up to limit matches. When query is empty, shallower paths come first.
func FuzzyMatchFiles(entries []FileEntry, query string, limit int) []FileEntry {
	if limit <= 0 {
		limit = defaultFuzzyFileLimit
	}
	q := strings.TrimSpace(query)
	if q == "" {
		out := make([]FileEntry, len(entries))
		copy(out, entries)
		sort.Slice(out, func(i, j int) bool {
			di := pathDepth(out[i].Path)
			dj := pathDepth(out[j].Path)
			if di != dj {
				return di < dj
			}
			if out[i].IsDir != out[j].IsDir {
				return out[i].IsDir
			}
			return out[i].Path < out[j].Path
		})
		if len(out) > limit {
			out = out[:limit]
		}
		return out
	}

	type scoredEntry struct {
		entry FileEntry
		score int
	}
	lowerQ := strings.ToLower(q)
	var matched []scoredEntry
	for _, e := range entries {
		if score, ok := scoreFileMatch(e, lowerQ); ok {
			matched = append(matched, scoredEntry{entry: e, score: score})
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].score != matched[j].score {
			return matched[i].score > matched[j].score
		}
		return matched[i].entry.Path < matched[j].entry.Path
	})
	if len(matched) > limit {
		matched = matched[:limit]
	}
	out := make([]FileEntry, len(matched))
	for i, m := range matched {
		out[i] = m.entry
	}
	return out
}

func pathDepth(p string) int {
	p = strings.TrimSuffix(p, "/")
	if p == "" {
		return 0
	}
	return strings.Count(p, "/")
}

func scoreFileMatch(entry FileEntry, lowerQ string) (int, bool) {
	lowerPath := strings.ToLower(entry.Path)
	trimmed := strings.TrimSuffix(lowerPath, "/")
	base := trimmed
	if idx := strings.LastIndexByte(trimmed, '/'); idx >= 0 {
		base = trimmed[idx+1:]
	}

	subScore, ok := subsequenceScore(lowerPath, lowerQ)
	if !ok {
		return 0, false
	}

	score := subScore
	switch {
	case base == lowerQ:
		score += 1000
	case strings.HasPrefix(base, lowerQ):
		score += 500
	case strings.Contains(base, lowerQ):
		score += 250
	}
	if strings.HasPrefix(lowerPath, lowerQ) {
		score += 200
	} else if strings.Contains(lowerPath, lowerQ) {
		score += 100
	}
	// Prefer shallower and shorter paths on ties.
	score -= pathDepth(entry.Path)*5 + len(entry.Path)
	if !entry.IsDir {
		score += 2
	}
	return score, true
}

func subsequenceScore(target, query string) (int, bool) {
	tRunes := []rune(target)
	qRunes := []rune(query)
	if len(qRunes) == 0 {
		return 0, true
	}

	ti := 0
	score := 0
	prevMatch := -2
	for _, qr := range qRunes {
		found := false
		for ti < len(tRunes) {
			if unicode.ToLower(tRunes[ti]) == qr {
				found = true
				if ti == 0 {
					score += 30
				} else {
					prev := tRunes[ti-1]
					switch prev {
					case '/':
						score += 25
					case '.', '_', '-':
						score += 15
					}
				}
				if ti == prevMatch+1 {
					score += 20
				} else if prevMatch >= 0 {
					score -= ti - prevMatch - 1
				}
				prevMatch = ti
				ti++
				break
			}
			ti++
		}
		if !found {
			return 0, false
		}
	}
	return score, true
}

type workspaceGitignore struct {
	rules          []workspaceIgnoreRule
	hasSegmentRule bool
}

type workspaceIgnoreRule struct {
	pattern   string
	negate    bool
	dirOnly   bool
	anchored  bool
	matchFull bool
}

func loadWorkspaceGitignore(root string) *workspaceGitignore {
	gi := &workspaceGitignore{}
	data, err := os.ReadFile(filepath.Join(root, ".gitignore"))
	if err != nil {
		return gi
	}
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), " \r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		r := workspaceIgnoreRule{}
		if strings.HasPrefix(line, "!") {
			r.negate = true
			line = line[1:]
		}
		if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		if strings.HasPrefix(line, "/") {
			r.anchored = true
			line = strings.TrimPrefix(line, "/")
		}
		if line == "" {
			continue
		}
		r.pattern = line
		r.matchFull = r.anchored || strings.Contains(line, "/")
		if !r.matchFull {
			gi.hasSegmentRule = true
		}
		gi.rules = append(gi.rules, r)
	}
	return gi
}

func (g *workspaceGitignore) ignored(relPath string, isDir bool) bool {
	if len(g.rules) == 0 {
		return false
	}
	relPath = filepath.ToSlash(relPath)
	base := relPath
	if i := strings.LastIndex(relPath, "/"); i >= 0 {
		base = relPath[i+1:]
	}
	var segs []string
	if g.hasSegmentRule {
		segs = strings.Split(relPath, "/")
	}
	result := false
	for _, r := range g.rules {
		if r.dirOnly && !isDir {
			continue
		}
		var match bool
		if r.matchFull {
			match, _ = filepath.Match(r.pattern, relPath)
		} else {
			match, _ = filepath.Match(r.pattern, base)
			if !match {
				for _, seg := range segs {
					if ok, _ := filepath.Match(r.pattern, seg); ok {
						match = true
						break
					}
				}
			}
		}
		if match {
			result = !r.negate
		}
	}
	return result
}
