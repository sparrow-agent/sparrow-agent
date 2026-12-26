package ui

import (
	"bufio"
	"container/heap"
	"context"
	"io"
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
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false
	}
	if err := cmd.Start(); err != nil {
		return nil, false
	}

	// Keep at most one budget of each type. Continue looking for directories
	// even when lexically earlier top-level files fill the file budget.
	files := make(map[string]bool)
	dirs := make(map[string]bool)
	entries := make([]FileEntry, 0, min(256, maxEntries))
	reserve := directoryReserve(maxEntries)
	reader := bufio.NewReaderSize(stdout, 64<<10)
	full := false
	for {
		raw, readErr := reader.ReadSlice(0)
		if readErr != nil {
			if readErr != io.EOF {
				cancel()
				_ = cmd.Wait()
				return nil, false
			}
			break
		}
		rel := strings.TrimPrefix(filepath.ToSlash(string(raw[:len(raw)-1])), "./")
		if rel == "" || files[rel] {
			continue
		}
		if len(entries) < maxEntries {
			files[rel] = true
			entries = append(entries, FileEntry{Path: rel})
		}
		for dir := pathDirSlash(rel); dir != "" && len(dirs) < maxEntries; dir = pathDirSlash(strings.TrimSuffix(dir, "/")) {
			if dirs[dir] {
				break
			}
			dirs[dir] = true
		}
		if len(entries) >= maxEntries && len(dirs) >= reserve {
			full = true
			cancel()
			break
		}
	}
	if err := cmd.Wait(); ctx.Err() != nil || err != nil && !full {
		return nil, false
	}
	names := make([]string, 0, len(dirs))
	for dir := range dirs {
		names = append(names, dir)
	}
	sort.Strings(names)
	return combineEntries(entries, names, maxEntries), true
}

// Reserve 20% for directories when available. Keep at least one file.
func directoryReserve(limit int) int { return min(limit-1, max(1, limit/5)) }

func combineEntries(files []FileEntry, dirs []string, limit int) []FileEntry {
	entries := files[:min(len(files), limit-min(directoryReserve(limit), len(dirs)))]
	for _, dir := range dirs[:min(len(dirs), limit-len(entries))] {
		entries = append(entries, FileEntry{Path: dir, IsDir: true})
	}
	sortFileEntries(entries)
	return entries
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

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func hasWindowsDrivePrefix(s string) bool {
	return len(s) >= 3 && isASCIIAlpha(s[0]) && s[1] == ':' && (s[2] == '/' || s[2] == '\\')
}

func isUNCPath(s string) bool {
	return strings.HasPrefix(s, `\\`)
}

// IsFilesystemPathQuery reports whether query targets an absolute or home-dir
// filesystem path rather than a workspace-relative path.
func IsFilesystemPathQuery(query string) bool {
	if query == "" {
		return false
	}
	return strings.HasPrefix(query, "/") ||
		query == "~" ||
		strings.HasPrefix(query, "~/") ||
		strings.HasPrefix(query, `~\`) ||
		hasWindowsDrivePrefix(query) ||
		isUNCPath(query) ||
		filepath.IsAbs(query)
}

// SplitFilesystemPathQuery splits an absolute or ~/ filesystem query into its
// normalized display directory prefix, the OS directory path to read, and the
// basename filter query. Bare "~" returns ok=false (handled via HomeDirEntry).
func SplitFilesystemPathQuery(query string) (displayDir, fsDir, baseQuery string, ok bool) {
	if strings.HasPrefix(query, "~/") || strings.HasPrefix(query, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", "", "", false
		}
		idx := strings.LastIndexAny(query, `/\`)
		if idx < 1 {
			return "", "", "", false
		}
		displayDir = strings.ReplaceAll(query[:idx+1], `\`, "/")
		rel := strings.ReplaceAll(query[2:idx+1], `\`, "/")
		fsDir = filepath.Join(home, filepath.FromSlash(rel))
		baseQuery = query[idx+1:]
		return displayDir, fsDir, baseQuery, true
	}
	if query == "~" {
		return "", "", "", false
	}
	if !(strings.HasPrefix(query, "/") || hasWindowsDrivePrefix(query) || isUNCPath(query) || filepath.IsAbs(query)) {
		return "", "", "", false
	}

	unc := isUNCPath(query)
	allowBackslash := os.PathSeparator == '\\' || hasWindowsDrivePrefix(query) || unc
	var idx int
	if allowBackslash {
		idx = strings.LastIndexAny(query, `/\`)
	} else {
		idx = strings.LastIndexByte(query, '/')
	}
	if idx < 0 {
		return "", "", "", false
	}
	rawDir := query[:idx+1]
	baseQuery = query[idx+1:]
	if unc {
		displayDir = `\\` + strings.ReplaceAll(rawDir[2:], `\`, "/")
		fsDir = rawDir
	} else {
		displayDir = strings.ReplaceAll(rawDir, `\`, "/")
		fsDir = filepath.FromSlash(displayDir)
	}
	return displayDir, fsDir, baseQuery, true
}

// HomeDirEntry returns the ~/ completion candidate when the user's home
// directory can be resolved.
func HomeDirEntry() (FileEntry, bool) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return FileEntry{}, false
	}
	return FileEntry{Path: "~/", IsDir: true}, true
}

// nameHeap keeps the lexically smallest names regardless of filesystem
// enumeration order. The largest retained name is the next to evict.
type nameHeap []string

func (h nameHeap) Len() int           { return len(h) }
func (h nameHeap) Less(i, j int) bool { return h[i] > h[j] }
func (h nameHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *nameHeap) Push(v any)        { *h = append(*h, v.(string)) }
func (h *nameHeap) Pop() any {
	n := len(*h) - 1
	v := (*h)[n]
	*h = (*h)[:n]
	return v
}
func (h *nameHeap) retain(name string, limit int) {
	if len(*h) < limit {
		heap.Push(h, name)
	} else if name < (*h)[0] {
		(*h)[0] = name
		heap.Fix(h, 0)
	}
}

// ListDirectoryEntries lists a single directory (non-recursively) for absolute
// or ~/ @-path completion, retaining dotfiles and resolving symlinks to
// directories (e.g. macOS /tmp -> private/tmp).
func ListDirectoryEntries(dir string) ([]FileEntry, error) {
	return listDirectoryEntries(dir, defaultMaxFileIndexEntries)
}

func listDirectoryEntries(dir string, limit int) ([]FileEntry, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var files, dirs nameHeap
	for {
		batch, err := f.ReadDir(256)
		if err != nil && err != io.EOF {
			return nil, err
		}
		for _, d := range batch {
			isDir := d.IsDir()
			if d.Type()&os.ModeSymlink != 0 {
				fi, statErr := os.Stat(filepath.Join(dir, d.Name()))
				isDir = statErr == nil && fi.IsDir()
			}
			if isDir {
				dirs.retain(d.Name()+"/", limit)
			} else {
				files.retain(d.Name(), limit)
			}
		}
		if err == io.EOF {
			break
		}
	}
	sort.Strings(files)
	sort.Strings(dirs)
	entries := make([]FileEntry, len(files))
	for i, name := range files {
		entries[i] = FileEntry{Path: name}
	}
	return combineEntries(entries, dirs, limit), nil
}

// MatchDirectoryEntries filters and ranks raw single-directory entries strictly
// by basename against baseQuery (hiding dotfiles unless baseQuery starts with
// ".") and returns new entries prefixed with displayDir.
func MatchDirectoryEntries(rawEntries []FileEntry, displayDir, baseQuery string, limit int) []FileEntry {
	showHidden := strings.HasPrefix(baseQuery, ".")
	visible := make([]FileEntry, 0, len(rawEntries))
	for _, e := range rawEntries {
		if !showHidden && strings.HasPrefix(e.Path, ".") {
			continue
		}
		visible = append(visible, e)
	}
	matched := FuzzyMatchFiles(visible, baseQuery, limit)
	out := make([]FileEntry, len(matched))
	for i, m := range matched {
		out[i] = FileEntry{
			Path:  displayDir + m.Path,
			IsDir: m.IsDir,
		}
	}
	return out
}

func expandHomePath(p string) string {
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return home
		}
		return p
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, filepath.FromSlash(strings.ReplaceAll(p[2:], `\`, "/")))
		}
	}
	return p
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
