// This file implements declarative skills (US-028, #45): a skill is a markdown
// file with a YAML frontmatter block (mirrors SKILL.md) that names a reusable
// capability. Loading a skill parses its metadata (name, description, optional
// tool allow-list and model) and its markdown body (the skill's system prompt),
// then materializes it as a sub-agent tool — so invoking a skill runs its body
// as the system prompt of a child agent loop, reusing the SubAgentTool
// abstraction rather than introducing a second execution path. Each skill's
// description is surfaced in the parent's capability list so the model can
// choose to delegate to it.
package runtime

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"gopkg.in/yaml.v3"
)

// SkillFrontmatter is the YAML metadata block at the head of a skill file.
type SkillFrontmatter struct {
	// Name is the skill identifier; it becomes the spawnable tool name. When
	// omitted it defaults to the file's base name (without extension).
	Name string `yaml:"name"`
	// Description tells the model what the skill does and when to use it. It is
	// injected into the capability list, so it should be action-oriented.
	Description string `yaml:"description"`
	// AllowedTools optionally restricts the tools the skill's sub-agent may use,
	// by tool name. Empty means "inherit the provided tool set as-is". Real
	// Claude Code skills write this either as a YAML list or as a single
	// scalar string (e.g. "Bash(foo:*), Read"), so it tolerates both forms.
	AllowedTools stringList `yaml:"allowed-tools"`
	// Model optionally pins the skill to a specific model; empty inherits.
	Model string `yaml:"model"`
	// DisableModelInvocation, when true, keeps the skill out of the system
	// prompt's <available_skills> list so the model cannot auto-invoke it; it
	// remains reachable only via its explicit "/name" slash command (mirrors pi's
	// disable-model-invocation frontmatter key). Defaults to false.
	DisableModelInvocation bool `yaml:"disable-model-invocation"`
}

// Agent Skills spec limits (mirrors pi/agentskills.io): a skill name is a short
// slug and a description is a single sentence, both bounded so they stay cheap
// to inject into the system prompt.
const (
	maxSkillNameLength        = 64
	maxSkillDescriptionLength = 1024
	// maxSkillFrontmatterBytes caps YAML frontmatter size during streaming parse
	// so adversarial or unterminated files cannot exhaust memory.
	maxSkillFrontmatterBytes = 64 * 1024
)

// skillNamePattern matches a valid skill name per the Agent Skills spec:
// lowercase ASCII letters, digits, and hyphens only.
var skillNamePattern = regexp.MustCompile(`^[a-z0-9-]+$`)

// validateSkillName reports why name violates the Agent Skills spec, or nil
// when it is valid: lowercase a-z/0-9/hyphen only, at most maxSkillNameLength
// characters, and no leading, trailing, or consecutive hyphens.
func validateSkillName(name string) error {
	if len(name) > maxSkillNameLength {
		return fmt.Errorf("name exceeds %d characters (%d)", maxSkillNameLength, len(name))
	}
	if !skillNamePattern.MatchString(name) {
		return fmt.Errorf("name %q contains invalid characters (allowed: lowercase a-z, 0-9, hyphen)", name)
	}
	if strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") {
		return fmt.Errorf("name %q must not start or end with a hyphen", name)
	}
	if strings.Contains(name, "--") {
		return fmt.Errorf("name %q must not contain consecutive hyphens", name)
	}
	return nil
}

// validateSkillDescription reports why description violates the spec, or nil
// when it is valid: non-empty and at most maxSkillDescriptionLength characters.
func validateSkillDescription(description string) error {
	if strings.TrimSpace(description) == "" {
		return errors.New("frontmatter missing required 'description'")
	}
	if len(description) > maxSkillDescriptionLength {
		return fmt.Errorf("description exceeds %d characters (%d)", maxSkillDescriptionLength, len(description))
	}
	return nil
}

// stringList is a []string that unmarshals from either a YAML sequence
// (- a\n- b) or a single scalar. A scalar is split on commas so the common
// Claude Code form `allowed-tools: Bash(foo:*), Read` parses into two entries.
// This tolerance matters: a strict []string field rejects the scalar form,
// which would make a skill written in that common convention fail to parse.
type stringList []string

// UnmarshalYAML accepts a scalar or a sequence node.
func (l *stringList) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		var s string
		if err := node.Decode(&s); err != nil {
			return err
		}
		parts := strings.Split(s, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if t := strings.TrimSpace(p); t != "" {
				out = append(out, t)
			}
		}
		*l = out
		return nil
	case yaml.SequenceNode:
		var ss []string
		if err := node.Decode(&ss); err != nil {
			return err
		}
		*l = ss
		return nil
	default:
		// An empty/null node leaves the list nil (no restriction).
		return nil
	}
}

// Skill is a parsed skill file: its metadata plus the markdown body that serves
// as the sub-agent's system prompt.
type Skill struct {
	Frontmatter SkillFrontmatter
	// Body is the markdown after the frontmatter block — the skill's instructions,
	// used as the child agent's system prompt.
	Body string
	// Path is the source file, retained for diagnostics.
	Path string
}

// SkillWarning is one non-fatal diagnostic discovered while loading a skill
// file: a spec violation that still loads the skill, or a malformed/unreadable
// file that was skipped. Path is the skill file (or skills directory for a
// directory read failure) and Reason is a short user-facing explanation.
type SkillWarning struct {
	Path   string
	Reason string
}

// singleLine flattens embedded line breaks and tabs so one warning always
// occupies its own indented line in the grouped block.
func singleLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.ReplaceAll(s, "\t", " ")
}

// FormatSkillWarnings groups warnings by file path into a compact startup
// block, matching pi's "[Skill warnings]" presentation. Paths are sorted so
// the output is deterministic; an empty warning list yields "".
func FormatSkillWarnings(warnings []SkillWarning) string {
	if len(warnings) == 0 {
		return ""
	}
	grouped := make(map[string][]string)
	var paths []string
	for _, w := range warnings {
		path := singleLine(w.Path)
		if _, ok := grouped[path]; !ok {
			paths = append(paths, path)
		}
		grouped[path] = append(grouped[path], singleLine(w.Reason))
	}
	sort.Strings(paths)
	var b strings.Builder
	b.WriteString("[Skill warnings]")
	for _, path := range paths {
		b.WriteString("\n  ")
		b.WriteString(path)
		for _, reason := range grouped[path] {
			b.WriteString("\n    ")
			b.WriteString(reason)
		}
	}
	return b.String()
}

// ParseSkill parses a skill's raw file content into a Skill. The file must open
// with a YAML frontmatter block delimited by lines containing only "---"; the
// remainder is the markdown body. Missing/malformed frontmatter or an empty
// description is a hard error (returning a nil Skill). Spec-style warnings
// (invalid name characters, description > 1024 chars) still return the parsed
// Skill alongside the warning error so callers can load it while surfacing
// diagnostics (matching pi's skill loader).
func ParseSkill(path string, content []byte) (*Skill, error) {
	sk, warns, err := parseSkill(path, content)
	if err != nil {
		return nil, fmt.Errorf("skill %s: %w", path, err)
	}
	if len(warns) > 0 {
		errs := make([]error, 0, len(warns))
		for _, w := range warns {
			errs = append(errs, fmt.Errorf("skill %s: %s", w.Path, w.Reason))
		}
		return sk, errors.Join(errs...)
	}
	return sk, nil
}

// ParseSkillFrontmatter streams only the leading YAML frontmatter block from r
// and stops immediately after the closing "---" fence, leaving Body empty.
// Frontmatter is hard-limited to 64 KiB; exceeding the limit or omitting the
// opening/closing fences returns an error. Non-fatal spec violations (invalid
// name, description > 1024 chars) are returned as SkillWarnings alongside the
// parsed Skill.
func ParseSkillFrontmatter(path string, r io.Reader) (*Skill, []SkillWarning, error) {
	br := bufio.NewReaderSize(r, 4096)
	fm, err := readFrontmatterStream(br)
	if err != nil {
		return nil, nil, err
	}
	return buildSkillFromFrontmatter(path, fm, "")
}

// ReadSkillBody skips the leading YAML frontmatter block in r and returns the
// trimmed markdown body. Frontmatter is still bounded by 64 KiB.
func ReadSkillBody(r io.Reader) (string, error) {
	br := bufio.NewReaderSize(r, 4096)
	if _, err := readFrontmatterStream(br); err != nil {
		return "", err
	}
	body, err := io.ReadAll(br)
	if err != nil {
		return "", fmt.Errorf("read skill body: %w", err)
	}
	return strings.TrimSpace(string(body)), nil
}

// LoadBody returns the skill's markdown body. If Body is already populated in
// memory (e.g. from ParseSkill or tests), it is returned as-is; otherwise the
// body is lazily read from Path without mutating s.Body so concurrent calls are
// race-free.
func (s *Skill) LoadBody() (string, error) {
	if s == nil {
		return "", errors.New("nil skill")
	}
	if s.Body != "" {
		return s.Body, nil
	}
	if s.Path == "" {
		return "", nil
	}
	f, err := os.Open(s.Path)
	if err != nil {
		return "", fmt.Errorf("open skill %s: %w", s.Path, err)
	}
	defer f.Close()
	body, err := ReadSkillBody(f)
	if err != nil {
		return "", fmt.Errorf("skill %s: %w", s.Path, err)
	}
	return body, nil
}

// readLineBounded reads a single line (including trailing '\n' if present) from
// br without buffering more than maxBytes. It sets tooLong if the line exceeds
// maxBytes before reaching '\n' or EOF.
func readLineBounded(br *bufio.Reader, maxBytes int) (line []byte, eof, tooLong bool, err error) {
	for {
		frag, rerr := br.ReadSlice('\n')
		if rerr == bufio.ErrBufferFull {
			if len(line)+len(frag) > maxBytes {
				return nil, false, true, nil
			}
			line = append(line, frag...)
			continue
		}
		if len(line)+len(frag) > maxBytes {
			return nil, rerr == io.EOF, true, nil
		}
		line = append(line, frag...)
		if rerr == io.EOF {
			return line, true, false, nil
		}
		if rerr != nil {
			return nil, false, false, rerr
		}
		return line, false, false, nil
	}
}

// readFrontmatterStream reads and returns the raw YAML bytes between the
// opening and closing "---" fences, stopping immediately after the closing
// fence so the body stays unread.
func readFrontmatterStream(br *bufio.Reader) ([]byte, error) {
	firstLine := true
	for {
		raw, eof, tooLong, err := readLineBounded(br, maxSkillFrontmatterBytes)
		if err != nil {
			return nil, fmt.Errorf("read skill frontmatter: %w", err)
		}
		if tooLong {
			return nil, errors.New("frontmatter exceeds 64 KiB limit")
		}
		if firstLine {
			raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
			firstLine = false
		}
		trimmed := bytes.TrimRight(raw, "\r\n")
		if len(trimmed) == 0 {
			if eof {
				return nil, fmt.Errorf("missing YAML frontmatter (file must start with '---')")
			}
			continue
		}
		if !bytes.Equal(trimmed, []byte("---")) {
			return nil, fmt.Errorf("missing YAML frontmatter (file must start with '---')")
		}
		break
	}

	var fm bytes.Buffer
	for {
		remaining := maxSkillFrontmatterBytes - fm.Len()
		// Allow up to 5 extra bytes for a closing "---\r\n" fence line when
		// frontmatter is right at the 64 KiB boundary.
		raw, eof, tooLong, err := readLineBounded(br, remaining+5)
		if err != nil {
			return nil, fmt.Errorf("read skill frontmatter: %w", err)
		}
		if tooLong {
			return nil, errors.New("frontmatter exceeds 64 KiB limit")
		}
		trimmed := bytes.TrimRight(raw, "\r\n")
		if bytes.Equal(trimmed, []byte("---")) {
			return fm.Bytes(), nil
		}
		if fm.Len()+len(raw) > maxSkillFrontmatterBytes {
			return nil, errors.New("frontmatter exceeds 64 KiB limit")
		}
		fm.Write(raw)
		if eof {
			return nil, fmt.Errorf("unterminated YAML frontmatter (missing closing '---')")
		}
	}
}

func buildSkillFromFrontmatter(path string, fm []byte, body string) (*Skill, []SkillWarning, error) {
	var meta SkillFrontmatter
	if err := yaml.Unmarshal(fm, &meta); err != nil {
		return nil, nil, fmt.Errorf("parse frontmatter: %w", err)
	}
	if meta.Name == "" {
		base := filepath.Base(path)
		meta.Name = strings.TrimSuffix(base, filepath.Ext(base))
	}
	if strings.TrimSpace(meta.Description) == "" {
		return nil, nil, errors.New("frontmatter missing required 'description'")
	}
	var warns []SkillWarning
	if err := validateSkillName(meta.Name); err != nil {
		warns = append(warns, SkillWarning{Path: path, Reason: err.Error()})
	}
	if err := validateSkillDescription(meta.Description); err != nil {
		warns = append(warns, SkillWarning{Path: path, Reason: err.Error()})
	}
	return &Skill{Frontmatter: meta, Body: body, Path: path}, warns, nil
}

// parseSkill is the structured core of ParseSkill: hard parse failures are
// returned as err (with a nil skill), while spec violations come back as
// non-fatal SkillWarnings alongside the parsed skill.
func parseSkill(path string, content []byte) (*Skill, []SkillWarning, error) {
	fm, body, err := splitFrontmatter(content)
	if err != nil {
		return nil, nil, err
	}
	return buildSkillFromFrontmatter(path, fm, strings.TrimSpace(string(body)))
}

// splitFrontmatter separates a leading "---"-delimited YAML block from the rest
// of the document. It returns the frontmatter bytes (without the fences) and
// the remaining body. It errors if the document does not open with a fence or
// the closing fence is missing.
func splitFrontmatter(content []byte) (frontmatter, body []byte, err error) {
	text := string(content)
	// Tolerate a UTF-8 BOM and leading blank lines before the opening fence.
	text = strings.TrimPrefix(text, "\ufeff")
	trimmed := strings.TrimLeft(text, "\r\n")
	if !strings.HasPrefix(trimmed, "---") {
		return nil, nil, fmt.Errorf("missing YAML frontmatter (file must start with '---')")
	}
	lines := strings.Split(trimmed, "\n")
	// lines[0] is the opening fence. Find the closing fence.
	var fmLines []string
	closeIdx := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], "\r") == "---" {
			closeIdx = i
			break
		}
		fmLines = append(fmLines, lines[i])
	}
	if closeIdx == -1 {
		return nil, nil, fmt.Errorf("unterminated YAML frontmatter (missing closing '---')")
	}
	bodyLines := lines[closeIdx+1:]
	return []byte(strings.Join(fmLines, "\n")), []byte(strings.Join(bodyLines, "\n")), nil
}

// LoadSkillsDir loads every "*.md" skill file in dir (non-recursively) plus any
// "<name>/SKILL.md" nested layout (mirrors the SKILL.md convention). Symlinked
// directories and skill files are followed, so links installed by skill managers
// load like real entries; a broken link is reported as a warning without hiding
// other skills. It returns the parsed skills sorted by name. A missing directory
// yields no skills and no error (skills are optional).
//
// This wrapper keeps the older error-shaped API by joining each warning as
// "skill <path>: <reason>". Callers that want grouped diagnostics should use
// LoadSkillsDirWithWarnings.
func LoadSkillsDir(dir string) ([]*Skill, error) {
	skills, warnings := LoadSkillsDirWithWarnings(dir)
	if len(warnings) == 0 {
		return skills, nil
	}
	errs := make([]error, 0, len(warnings))
	for _, w := range warnings {
		errs = append(errs, fmt.Errorf("skill %s: %s", w.Path, w.Reason))
	}
	return skills, errors.Join(errs...)
}

// LoadSkillsDirWithWarnings loads skills like LoadSkillsDir and returns every
// non-fatal diagnostic as structured SkillWarnings instead of one joined error:
// symlinked skill directories and files are followed, and malformed, unreadable
// or broken-link files are skipped and reported, while spec violations
// (invalid name, over-long description) are reported alongside the loaded skill.
// A missing directory yields (nil, nil). Skills are sorted by name; warnings
// are grouped per file by FormatSkillWarnings when displayed.
func LoadSkillsDirWithWarnings(dir string) ([]*Skill, []SkillWarning) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []SkillWarning{{Path: dir, Reason: fmt.Sprintf("read skills dir: %v", err)}}
	}
	type loadedSkill struct {
		skill  *Skill
		nested bool
	}
	byName := make(map[string]loadedSkill)
	var warnings []SkillWarning
	for _, e := range entries {
		var path string
		var nested bool
		isDir := e.IsDir()
		if e.Type()&os.ModeSymlink != 0 {
			link := filepath.Join(dir, e.Name())
			info, err := os.Stat(link)
			if err != nil {
				warnings = append(warnings, SkillWarning{Path: link, Reason: fmt.Sprintf("resolve symlink: %v", err)})
				continue
			}
			isDir = info.IsDir()
		}
		switch {
		case isDir:
			// Nested layout: <dir>/<name>/SKILL.md.
			candidate := filepath.Join(dir, e.Name(), "SKILL.md")
			if info, statErr := os.Stat(candidate); statErr != nil || !info.Mode().IsRegular() {
				continue
			}
			path = candidate
			nested = true
		case strings.EqualFold(filepath.Ext(e.Name()), ".md"):
			path = filepath.Join(dir, e.Name())
		default:
			continue
		}
		f, openErr := os.Open(path)
		if openErr != nil {
			warnings = append(warnings, SkillWarning{Path: path, Reason: fmt.Sprintf("read skill file: %v", openErr)})
			continue
		}
		skill, warns, parseErr := ParseSkillFrontmatter(path, f)
		_ = f.Close()
		if parseErr != nil {
			// Hard parse failures return a nil skill, so record and skip it.
			warnings = append(warnings, SkillWarning{Path: path, Reason: parseErr.Error()})
			continue
		}
		warnings = append(warnings, warns...)
		name := skill.Frontmatter.Name
		if prev, dup := byName[name]; dup {
			// Nested <name>/SKILL.md wins over flat <name>.md; otherwise first
			// alphabetically wins for determinism.
			if nested && !prev.nested {
				warnings = append(warnings, SkillWarning{
					Path:   prev.skill.Path,
					Reason: fmt.Sprintf("skill %q shadowed by %s", name, skill.Path),
				})
				byName[name] = loadedSkill{skill: skill, nested: nested}
			} else {
				warnings = append(warnings, SkillWarning{
					Path:   skill.Path,
					Reason: fmt.Sprintf("skill %q shadowed by %s", name, prev.skill.Path),
				})
			}
			continue
		}
		byName[name] = loadedSkill{skill: skill, nested: nested}
	}
	skills := make([]*Skill, 0, len(byName))
	for _, ls := range byName {
		skills = append(skills, ls.skill)
	}
	sort.Slice(skills, func(i, j int) bool {
		return skills[i].Frontmatter.Name < skills[j].Frontmatter.Name
	})
	return skills, warnings
}

// SubAgentSpec turns a skill into a sub-agent spec: the skill body becomes the
// child's system prompt, the description is surfaced to the model, and the tool
// set is the provided tools filtered by AllowedTools (when set). newRunConfig
// builds each child run's configuration; it receives the resolved tool set so
// the caller can wire a matching registry.
func (s *Skill) SubAgentSpec(tools []agentcore.AgentTool, newRunConfig func(tools []agentcore.AgentTool) RunConfig) SubAgentSpec {
	resolved := filterToolsByName(tools, s.Frontmatter.AllowedTools)
	body := s.Body
	if body == "" && s.Path != "" {
		if loaded, err := s.LoadBody(); err == nil {
			body = loaded
		} else {
			fmt.Fprintf(os.Stderr, "sparrow: skill %q load body failed: %v\n", s.Frontmatter.Name, err)
		}
	}
	return SubAgentSpec{
		Name:         s.Frontmatter.Name,
		Description:  s.Frontmatter.Description,
		SystemPrompt: body,
		Tools:        resolved,
		NewRunConfig: func() RunConfig { return newRunConfig(resolved) },
	}
}

// SkillTool materializes a skill as an invocable sub-agent tool.
func (s *Skill) SkillTool(tools []agentcore.AgentTool, newRunConfig func(tools []agentcore.AgentTool) RunConfig) *SubAgentTool {
	return NewSubAgentTool(s.SubAgentSpec(tools, newRunConfig))
}

// SlashCommand exposes the skill as a "/name" slash command (mirrors Claude Code's
// /skill-name invocation). Invoking it expands to the skill's instructions (its
// markdown body) as the prompt, with any arguments appended, so the skill runs
// in the current conversation. It is a prompt command (not an action): the
// expanded text is fed to the agent loop as the next user turn.
func (s *Skill) SlashCommand() SlashCommand {
	return SlashCommand{
		Name:        s.Frontmatter.Name,
		Description: s.Frontmatter.Description,
		Source:      SourceUser,
		Expand: func(args string) string {
			body := s.Body
			if loaded, err := s.LoadBody(); err == nil {
				body = loaded
			} else {
				fmt.Fprintf(os.Stderr, "sparrow: skill %q load body failed: %v\n", s.Frontmatter.Name, err)
			}
			if strings.Contains(body, "$ARGUMENTS") {
				return strings.ReplaceAll(body, "$ARGUMENTS", args)
			}
			if strings.TrimSpace(args) == "" {
				return body
			}
			return body + "\n\n" + args
		},
	}
}

// skillIndexSummaryRunes bounds the summary kept in the <available_skills>
// index. A real skills directory holds dozens of skills whose descriptions run
// to hundreds of characters (the Agent Skills spec allows 1024), and injecting
// them in full costs thousands of prompt tokens on every single turn. The
// index is a shortlist, not the spec: the skill's own file — which the model
// reads on a match — carries the full description, so the index only needs
// enough leading text to make a first cut. 80 runes covers the "what it does /
// when to use it" clause that descriptions lead with, at a fraction of the cost.
const skillIndexSummaryRunes = 80

// FormatSkillsForPrompt renders the visible skills as an <available_skills>
// index for injection into the system prompt (mirrors pi's
// formatSkillsForPrompt). It implements two-tier progressive disclosure: the
// prompt carries a one-line summary per skill (name, a bounded description
// summary, and the absolute SKILL.md path) while the full description and the
// skill body stay on disk until the model reads the file for a candidate.
//
// One dense line per skill, rather than an XML element per field, is what keeps
// the block affordable: at 60+ skills the per-field markup alone cost more than
// the summaries themselves.
//
// Skills with DisableModelInvocation == true are excluded (they remain
// reachable only via their explicit "/name" slash command). When no visible
// skill remains, it returns the empty string so callers can append
// unconditionally without altering a skill-free prompt.
func FormatSkillsForPrompt(skills []*Skill) string {
	return FormatSkillsForPromptWithLoader(skills, "read")
}

// FormatSkillsForPromptWithLoader renders the visible skills block using the
// specified loader tool instruction ("read" or "bash").
func FormatSkillsForPromptWithLoader(skills []*Skill, loader string) string {
	visible := make([]*Skill, 0, len(skills))
	for _, s := range skills {
		if s != nil && !s.Frontmatter.DisableModelInvocation {
			visible = append(visible, s)
		}
	}
	if len(visible) == 0 {
		return ""
	}
	loadLine := "Use the read tool to load a skill's file when a task matches its summary."
	if loader == "bash" {
		loadLine = "Use the bash tool (for example, cat) to load a skill's file when a task matches its summary."
	}
	lines := []string{
		"\n\nThe following skills provide specialized instructions for specific tasks.",
		"Each line is a one-line summary; the skill's file holds the full description and instructions.",
		loadLine,
		"When a skill file references a relative path, resolve it against the skill directory (parent of SKILL.md / dirname of the path) and use that absolute path in tool commands.",
		"",
		"<available_skills>",
	}
	for _, s := range visible {
		lines = append(lines, "- "+escapeXML(s.Frontmatter.Name)+": "+
			escapeXML(compactSkillSummary(s.Frontmatter.Description))+
			" ["+escapeXML(skillLocation(s.Path))+"]")
	}
	lines = append(lines, "</available_skills>")
	return strings.Join(lines, "\n")
}

// compactSkillSummary flattens a description onto one line and bounds it to
// skillIndexSummaryRunes, so a single skill cannot blow up the index or break
// the one-line-per-skill layout. Whitespace (including the newlines a YAML
// block scalar leaves in the description) collapses to single spaces, and the
// cut prefers a word boundary, marking the elision with an ellipsis.
func compactSkillSummary(desc string) string {
	flat := strings.Join(strings.Fields(desc), " ")
	r := []rune(flat)
	if len(r) <= skillIndexSummaryRunes {
		return flat
	}
	cut := string(r[:skillIndexSummaryRunes])
	if i := strings.LastIndexAny(cut, " ,;"); i >= 0 && len([]rune(cut[:i])) >= skillIndexSummaryRunes/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,;") + "\u2026"
}

// skillLocation returns the absolute path to a skill file so the model can load
// it with the read tool regardless of the working directory. It falls back to
// the original path if resolution fails.
func skillLocation(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// escapeXML escapes the five XML special characters so a skill's name or
// description cannot break the surrounding markup.
func escapeXML(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}

// filterToolsByName keeps only tools whose Name is in allow. An empty allow
// list means "no restriction" and returns the input unchanged.
func filterToolsByName(tools []agentcore.AgentTool, allow []string) []agentcore.AgentTool {
	if len(allow) == 0 {
		return tools
	}
	set := make(map[string]bool, len(allow))
	for _, n := range allow {
		set[n] = true
	}
	out := make([]agentcore.AgentTool, 0, len(tools))
	for _, t := range tools {
		if set[t.Name()] {
			out = append(out, t)
		}
	}
	return out
}
