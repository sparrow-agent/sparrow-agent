// This file implements the search tools (US-019): grep (search file contents by
// regexp with optional glob filtering), find (locate files by name glob), and ls
// (list a directory, distinguishing files from directories). All three resolve
// paths against a Root with the same boundary guard as the other tools and skip
// paths ignored by the workspace .gitignore. They are read-only → parallel.
package agenttool

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

// searchMaxResults caps the number of matches/entries any single search returns
// so a broad query cannot flood the model's context.
const searchMaxResults = 1000

// resolveWithin resolves p against root and verifies it stays within it. It is
// the single workspace-boundary policy shared by every file tool: the search
// tools call it directly, and ReadTool/WriteTool/EditTool.resolvePath delegate
// to it, so the path-traversal guard lives in exactly one place.
//
// Resolution and boundary checking both use left-to-right physical (POSIX
// namei) symlink resolution via evalSymlinksPreserveMissing (handling dangling
// symlinks and not-yet-created trailing segments). Returning the exact physical
// path that was validated keeps callers from silently operating on a different
// lexically-cleaned target when ".." follows an in-workspace symlink (e.g.
// link -> sub/deep with "link/../a.txt" resolves to sub/a.txt, not a.txt), and
// naturally treats a root spelled through a symlink (/tmp/task) and its target
// (/private/tmp/task) as the same workspace.
func resolveWithin(root, p string) (string, error) {
	if root == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("cannot determine working directory: %w", err)
		}
		root = wd
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("invalid root: %w", err)
	}
	raw := p
	if !filepath.IsAbs(p) {
		if filepath.VolumeName(p) != "" {
			return "", fmt.Errorf("path %q is outside the workspace root", p)
		}
		if p == "" {
			raw = absRoot
		} else {
			raw = strings.TrimRight(absRoot, string(filepath.Separator)) + string(filepath.Separator) + p
		}
	}
	realRoot, err := evalSymlinksPreserveMissing(absRoot)
	if err != nil {
		return "", fmt.Errorf("path %q is outside the workspace root", p)
	}
	realRaw, err := evalSymlinksPreserveMissing(raw)
	if err != nil {
		return "", fmt.Errorf("path %q is outside the workspace root", p)
	}
	realRel, err := filepath.Rel(realRoot, realRaw)
	if err != nil || realRel == ".." || strings.HasPrefix(realRel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q is outside the workspace root", p)
	}
	return realRaw, nil
}

const maxSymlinkEvalDepth = 40

// splitRawPath splits p on os path separators without calling filepath.Clean,
// preserving ".." segments that follow symlinks so POSIX left-to-right
// resolution cannot be bypassed by lexical collapsing.
func splitRawPath(p string) []string {
	sep := string(filepath.Separator)
	if filepath.Separator != '/' {
		p = strings.ReplaceAll(p, "/", sep)
	}
	return strings.Split(p, sep)
}

// evalSymlinksPreserveMissing resolves symlinks left-to-right (POSIX namei
// semantics), including dangling symlinks and trailing missing components.
func evalSymlinksPreserveMissing(path string) (string, error) {
	if !filepath.IsAbs(path) {
		var err error
		path, err = filepath.Abs(path)
		if err != nil {
			return "", err
		}
	}
	vol := filepath.VolumeName(path)
	resolved := vol + string(filepath.Separator)
	q := splitRawPath(path[len(vol):])
	missingDepth := 0
	symlinks := 0

	for len(q) > 0 {
		seg := q[0]
		q = q[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			resolved = filepath.Dir(resolved)
			if missingDepth > 0 {
				missingDepth--
			}
			continue
		}
		if missingDepth > 0 {
			missingDepth++
			resolved = filepath.Join(resolved, seg)
			continue
		}
		cand := filepath.Join(resolved, seg)
		info, err := os.Lstat(cand)
		if os.IsNotExist(err) {
			missingDepth = 1
			resolved = cand
			continue
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			symlinks++
			if symlinks > maxSymlinkEvalDepth {
				return "", fmt.Errorf("too many levels of symbolic links")
			}
			target, err := os.Readlink(cand)
			if err != nil {
				return "", err
			}
			tVol := filepath.VolumeName(target)
			switch {
			case filepath.IsAbs(target):
				resolved = tVol + string(filepath.Separator)
				target = target[len(tVol):]
			case tVol != "":
				// Drive-relative Windows target (e.g. "D:file"): fail closed.
				return "", fmt.Errorf("unsupported drive-relative symlink target %q", target)
			case len(target) > 0 && (target[0] == filepath.Separator || target[0] == '/'):
				// Drive-rooted Windows target (e.g. `\outside\file` or `/outside/file`).
				resolved = filepath.VolumeName(resolved) + string(filepath.Separator)
			}
			tSegs := splitRawPath(target)
			next := make([]string, 0, len(tSegs)+len(q))
			next = append(next, tSegs...)
			next = append(next, q...)
			q = next
			continue
		}
		resolved = cand
	}
	return resolved, nil
}

// resolveWithinAny resolves p against the first root that contains it, trying
// roots in order. It exists so the file tools can additionally permit trusted
// out-of-workspace roots (the skills directory) whose absolute SKILL.md paths
// sparrow itself advertises in the system prompt: without this, the workspace guard
// would reject the very paths the model is instructed to read or author. Empty
// roots are skipped; if none contain p, the standard workspace-escape error is
// returned.
func resolveWithinAny(roots []string, p string) (string, error) {
	var lastErr error
	for _, root := range roots {
		if root == "" {
			continue
		}
		full, err := resolveWithin(root, p)
		if err == nil {
			return full, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return "", lastErr
	}
	// No usable roots supplied: fall back to the default (cwd) policy.
	return resolveWithin("", p)
}

// ReadRootAllower is implemented by read-only file/search tools that can expand
// their allowed read roots at runtime when a user explicitly references an
// external path via @path. Write/edit tools must never implement it.
type ReadRootAllower interface {
	AllowReadRoots(paths ...string)
}

// ReadRootProvider is implemented by read-only tools that retain dynamically
// granted read roots (via AllowReadRoots) so child sub-agent tool sets can
// inherit them without copying static ExtraRoots.
type ReadRootProvider interface {
	AllowedReadRoots() []string
}

// AllowReadRoots grants read-only access to the given absolute paths on every
// tool in tools implementing ReadRootAllower. Empty paths and filesystem roots
// (such as "/" or "C:\") are ignored.
func AllowReadRoots(tools []agentcore.AgentTool, paths ...string) {
	if len(paths) == 0 {
		return
	}
	for _, t := range tools {
		if a, ok := t.(ReadRootAllower); ok {
			a.AllowReadRoots(paths...)
		}
	}
}

// CollectAllowedReadRoots collects and deduplicates dynamically granted read
// roots from every tool in tools implementing ReadRootProvider, preserving
// first-seen order. Returns nil when no dynamic roots are set.
func CollectAllowedReadRoots(tools []agentcore.AgentTool) []string {
	var out []string
	var seen map[string]struct{}
	for _, t := range tools {
		p, ok := t.(ReadRootProvider)
		if !ok {
			continue
		}
		for _, root := range p.AllowedReadRoots() {
			if root == "" {
				continue
			}
			if seen == nil {
				seen = make(map[string]struct{})
			}
			if _, dup := seen[root]; dup {
				continue
			}
			seen[root] = struct{}{}
			out = append(out, root)
		}
	}
	return out
}

type extraRootSet struct {
	mu    sync.RWMutex
	roots []string
}

func (s *extraRootSet) add(paths ...string) {
	if len(paths) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range paths {
		if p == "" {
			continue
		}
		clean := filepath.Clean(p)
		if !filepath.IsAbs(clean) {
			abs, err := filepath.Abs(clean)
			if err != nil {
				continue
			}
			clean = abs
		}
		if filepath.Dir(clean) == clean {
			// Never allow filesystem roots such as "/" or "C:\".
			continue
		}
		if real, err := evalSymlinksPreserveMissing(clean); err == nil && filepath.Dir(real) == real {
			continue
		}
		dup := false
		for _, existing := range s.roots {
			if existing == clean {
				dup = true
				break
			}
		}
		if !dup {
			s.roots = append(s.roots, clean)
		}
	}
}

func (s *extraRootSet) snapshot(static []string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.roots) == 0 {
		return static
	}
	out := make([]string, 0, len(static)+len(s.roots))
	out = append(out, static...)
	out = append(out, s.roots...)
	return out
}

// resolvePathWithRoot resolves p against primaryRoot first, then against each
// entry in extraRoots. It returns both the symlink-resolved target path and the
// resolved root that authorized it (either primaryRoot or the matched extra
// root). Relative paths are always resolved against primaryRoot; Windows
// drive-relative paths fail closed.
func resolvePathWithRoot(primaryRoot string, extraRoots []string, p string) (full, matchedRoot string, err error) {
	full, err = resolveWithin(primaryRoot, p)
	if err == nil {
		realPrimary, rerr := resolveWithin(primaryRoot, "")
		if rerr != nil {
			return "", "", rerr
		}
		return full, realPrimary, nil
	}
	if len(extraRoots) == 0 {
		return "", "", err
	}
	if primaryRoot == "" {
		wd, wdErr := os.Getwd()
		if wdErr != nil {
			return "", "", err
		}
		primaryRoot = wd
	}
	absPrimary, absErr := filepath.Abs(primaryRoot)
	if absErr != nil {
		return "", "", err
	}
	raw := p
	if !filepath.IsAbs(p) {
		if filepath.VolumeName(p) != "" {
			return "", "", fmt.Errorf("path %q is outside the workspace root", p)
		}
		if p == "" {
			raw = absPrimary
		} else {
			raw = strings.TrimRight(absPrimary, string(filepath.Separator)) + string(filepath.Separator) + p
		}
	}
	realRaw, rerr := evalSymlinksPreserveMissing(raw)
	if rerr != nil {
		return "", "", err
	}
	for _, extra := range extraRoots {
		if extra == "" {
			continue
		}
		absExtra, aerr := filepath.Abs(extra)
		if aerr != nil {
			continue
		}
		realExtra, eerr := evalSymlinksPreserveMissing(absExtra)
		if eerr != nil {
			continue
		}
		rel, relErr := filepath.Rel(realExtra, realRaw)
		if relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return realRaw, realExtra, nil
		}
	}
	return "", "", err
}

// gitignore is a minimal .gitignore matcher. It supports the common subset:
// blank lines and #-comments are skipped; a leading "/" anchors to the root;
// a trailing "/" matches directories only; "!" negation re-includes; and plain
// patterns match by base name or path via filepath.Match. It is intentionally
// not a full gitignore implementation (no "**" spanning, no nested .gitignore).
type gitignore struct {
	rules []ignoreRule
	// hasSegmentRule is true when at least one rule matches by path segment
	// (non-anchored, no "/"). Only then does ignored() need to split relPath into
	// segments, so the common all-anchored case skips the split entirely.
	hasSegmentRule bool
}

type ignoreRule struct {
	pattern  string
	negate   bool
	dirOnly  bool
	anchored bool
	// matchFull is precomputed at load time: an anchored pattern, or one that
	// contains a "/", matches against the full relative path; otherwise the rule
	// matches by base name or any single path segment. Hoisting this out of the
	// per-file loop avoids a strings.Contains scan for every file × rule.
	matchFull bool
}

// loadGitignore reads root/.gitignore. A missing file yields an empty matcher
// (matches nothing), never an error.
func loadGitignore(root string) *gitignore {
	gi := &gitignore{}
	data, err := os.ReadFile(filepath.Join(root, ".gitignore"))
	if err != nil {
		return gi
	}
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), " ")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		r := ignoreRule{}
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

// ignored reports whether relPath (slash-separated, relative to root) is ignored.
// isDir refines dir-only rules. Later rules win, so a negation can re-include.
//
// The relPath is split into segments at most once per call (only when a
// segment-matching rule exists), rather than re-splitting inside the rule loop:
// this keeps the per-file cost O(rules) instead of O(rules × pathSegments),
// which matters because ignored() is called for every entry of a WalkDir.
func (g *gitignore) ignored(relPath string, isDir bool) bool {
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
				// A non-anchored pattern also matches any path component,
				// so an ignored directory hides everything beneath it.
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

// GrepTool searches file contents by regexp under Root, honoring .gitignore.
type GrepTool struct {
	// Root bounds the search; empty defaults to the current working directory.
	Root string
	// ExtraRoots are additional trusted read-only directories or files.
	ExtraRoots   []string
	dynamicRoots extraRootSet
}

// AllowReadRoots implements ReadRootAllower.
func (t *GrepTool) AllowReadRoots(paths ...string) {
	t.dynamicRoots.add(paths...)
}

// AllowedReadRoots implements ReadRootProvider.
func (t *GrepTool) AllowedReadRoots() []string {
	return t.dynamicRoots.snapshot(nil)
}

type grepToolArgs struct {
	// Pattern is the regexp to search for (Go regexp syntax).
	Pattern string `json:"pattern"`
	// Path optionally scopes the search to a subdirectory (relative to Root).
	Path string `json:"path,omitempty"`
	// Glob optionally filters files by base-name glob (e.g. "*.go").
	Glob string `json:"glob,omitempty"`
}

func (t *GrepTool) Name() string { return "grep" }
func (t *GrepTool) Description() string {
	return "Search file contents by regular expression under the workspace, " +
		"optionally filtering files by glob. Skips .gitignore'd paths."
}
func (t *GrepTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (t *GrepTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": {"type": "string", "description": "Regular expression to search for."},
    "path":    {"type": "string", "description": "Subdirectory to scope the search to (relative to the workspace root)."},
    "glob":    {"type": "string", "description": "Filter files by base-name glob, e.g. *.go."}
  },
  "required": ["pattern"],
  "additionalProperties": false
}`)
}

func (t *GrepTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	a, bad := decodeArgs[grepToolArgs](args, "grep")
	if bad != nil {
		return *bad, nil
	}
	if a.Pattern == "" {
		return errorResult("grep: pattern is required"), nil
	}
	re, err := regexp.Compile(a.Pattern)
	if err != nil {
		return errorResult(fmt.Sprintf("grep: invalid pattern: %v", err)), nil
	}
	root, err := resolveWithin(t.Root, "")
	if err != nil {
		return errorResult("grep: " + err.Error()), nil
	}
	start := root
	effectiveRoot := root
	if a.Path != "" {
		if start, effectiveRoot, err = resolvePathWithRoot(t.Root, t.dynamicRoots.snapshot(t.ExtraRoots), a.Path); err != nil {
			return errorResult("grep: " + err.Error()), nil
		}
	}
	gi := loadGitignore(effectiveRoot)

	var matches []string
	count := 0
	scanBuf := make([]byte, 0, scanBufInit)
	walkErr := filepath.WalkDir(start, func(path string, d os.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil {
			return nil // skip unreadable entries
		}
		rel, _ := filepath.Rel(effectiveRoot, path)
		if rel == "." && d.IsDir() {
			return nil
		}
		if rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if gi.ignored(rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if a.Glob != "" {
			if ok, _ := filepath.Match(a.Glob, d.Name()); !ok {
				return nil
			}
		}
		if d.Type()&os.ModeSymlink != 0 {
			if _, err := resolveWithin(effectiveRoot, path); err != nil {
				return nil
			}
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		displayPath := rel
		if effectiveRoot != root {
			displayPath = path
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(scanBuf, grepScanBufMax)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			line := sc.Text()
			if re.MatchString(line) {
				matches = append(matches, fmt.Sprintf("%s:%d:%s", displayPath, lineNo, line))
				count++
				if count >= searchMaxResults {
					return filepath.SkipAll
				}
			}
		}
		return nil
	})
	if walkErr != nil {
		return errorResult(fmt.Sprintf("grep: %v", walkErr)), nil
	}

	msg := fmt.Sprintf("%d match(es) for %q", len(matches), a.Pattern)
	if len(matches) > 0 {
		msg += "\n" + strings.Join(matches, "\n")
	}
	if count >= searchMaxResults {
		msg += fmt.Sprintf("\n[truncated at %d matches]", searchMaxResults)
	}
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(msg)},
		Details: map[string]any{"matches": len(matches)},
	}, nil
}

// FindTool locates files by base-name glob under Root, honoring .gitignore.
type FindTool struct {
	// Root bounds the search; empty defaults to the current working directory.
	Root string
	// ExtraRoots are additional trusted read-only directories or files.
	ExtraRoots   []string
	dynamicRoots extraRootSet
}

// AllowReadRoots implements ReadRootAllower.
func (t *FindTool) AllowReadRoots(paths ...string) {
	t.dynamicRoots.add(paths...)
}

// AllowedReadRoots implements ReadRootProvider.
func (t *FindTool) AllowedReadRoots() []string {
	return t.dynamicRoots.snapshot(nil)
}

type findToolArgs struct {
	// Glob is the base-name glob to match (e.g. "*.go").
	Glob string `json:"glob"`
	// Path optionally scopes the search to a subdirectory (relative to Root).
	Path string `json:"path,omitempty"`
}

func (t *FindTool) Name() string { return "find" }
func (t *FindTool) Description() string {
	return "Find files by base-name glob under the workspace. Skips .gitignore'd paths."
}
func (t *FindTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (t *FindTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "glob": {"type": "string", "description": "Base-name glob to match, e.g. *.go."},
    "path": {"type": "string", "description": "Subdirectory to scope the search to (relative to the workspace root)."}
  },
  "required": ["glob"],
  "additionalProperties": false
}`)
}

func (t *FindTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	a, bad := decodeArgs[findToolArgs](args, "find")
	if bad != nil {
		return *bad, nil
	}
	if a.Glob == "" {
		return errorResult("find: glob is required"), nil
	}
	root, err := resolveWithin(t.Root, "")
	if err != nil {
		return errorResult("find: " + err.Error()), nil
	}
	start := root
	effectiveRoot := root
	if a.Path != "" {
		if start, effectiveRoot, err = resolvePathWithRoot(t.Root, t.dynamicRoots.snapshot(t.ExtraRoots), a.Path); err != nil {
			return errorResult("find: " + err.Error()), nil
		}
	}
	gi := loadGitignore(effectiveRoot)

	var found []string
	walkErr := filepath.WalkDir(start, func(path string, d os.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(effectiveRoot, path)
		if rel == "." && d.IsDir() {
			return nil
		}
		if rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if gi.ignored(rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if ok, _ := filepath.Match(a.Glob, d.Name()); ok {
			displayPath := rel
			if effectiveRoot != root {
				displayPath = path
			}
			found = append(found, displayPath)
			if len(found) >= searchMaxResults {
				return filepath.SkipAll
			}
		}
		return nil
	})
	if walkErr != nil {
		return errorResult(fmt.Sprintf("find: %v", walkErr)), nil
	}
	sort.Strings(found)

	msg := fmt.Sprintf("%d file(s) matching %q", len(found), a.Glob)
	if len(found) > 0 {
		msg += "\n" + strings.Join(found, "\n")
	}
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(msg)},
		Details: map[string]any{"count": len(found)},
	}, nil
}

// LsTool lists the entries of a directory, distinguishing files from directories.
type LsTool struct {
	// Root bounds the listing; empty defaults to the current working directory.
	Root string
	// ExtraRoots are additional trusted read-only directories.
	ExtraRoots   []string
	dynamicRoots extraRootSet
}

// AllowReadRoots implements ReadRootAllower.
func (t *LsTool) AllowReadRoots(paths ...string) {
	t.dynamicRoots.add(paths...)
}

// AllowedReadRoots implements ReadRootProvider.
func (t *LsTool) AllowedReadRoots() []string {
	return t.dynamicRoots.snapshot(nil)
}

type lsToolArgs struct {
	// Path is the directory to list, relative to Root (empty = Root itself).
	Path string `json:"path,omitempty"`
}

func (t *LsTool) Name() string { return "ls" }
func (t *LsTool) Description() string {
	return "List a directory's entries, marking directories with a trailing slash."
}
func (t *LsTool) ExecutionMode() agentcore.ToolExecutionMode { return agentcore.ToolExecutionParallel }
func (t *LsTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "description": "Directory to list, relative to the workspace root."}
  },
  "additionalProperties": false
}`)
}

func (t *LsTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	a, bad := decodeArgs[lsToolArgs](args, "ls")
	if bad != nil {
		return *bad, nil
	}
	full, _, err := resolvePathWithRoot(t.Root, t.dynamicRoots.snapshot(t.ExtraRoots), a.Path)
	if err != nil {
		return errorResult("ls: " + err.Error()), nil
	}
	info, err := os.Stat(full)
	if err != nil {
		if os.IsNotExist(err) {
			return errorResult(fmt.Sprintf("ls: %q does not exist", a.Path)), nil
		}
		return errorResult(fmt.Sprintf("ls: cannot stat %q: %v", a.Path, err)), nil
	}
	if !info.IsDir() {
		return errorResult(fmt.Sprintf("ls: %q is not a directory", a.Path)), nil
	}
	entries, err := os.ReadDir(full)
	if err != nil {
		return errorResult(fmt.Sprintf("ls: cannot read %q: %v", a.Path, err)), nil
	}

	var dirs, files []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name()+"/")
		} else {
			files = append(files, e.Name())
		}
	}
	sort.Strings(dirs)
	sort.Strings(files)
	lines := append(dirs, files...)

	label := a.Path
	if label == "" {
		label = "."
	}
	msg := fmt.Sprintf("%s (%d dir(s), %d file(s))", label, len(dirs), len(files))
	if len(lines) > 0 {
		msg += "\n" + strings.Join(lines, "\n")
	}
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(msg)},
		Details: map[string]any{"dirs": len(dirs), "files": len(files)},
	}, nil
}
