package ui

import (
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

type fileRef struct {
	displayPath  string
	resolvedPath string
	isDir        bool
}

const trailingMentionPunct = ",.;:)]?!，。；：！？、）】」》"

// splitMentionDelimiters are characters that commonly follow a file mention in
// prose without an intervening space (e.g. "看看 @main.go，还有 @pkg/。").
const splitMentionDelimiters = ",;:)]?!，。；：！？、）】」》"

// resolveFileMentions scans text for @path and @"path with spaces" mentions
// that resolve to existing files or directories under baseDir (or CWD when empty).
// Mentions that do not exist on disk, inline emails (no leading whitespace), and
// @image: tokens are left untouched.
func resolveFileMentions(text, baseDir string, seenImages, seenRefs map[string]bool) ([]agentcore.ImageContent, []fileRef) {
	var imgs []agentcore.ImageContent
	var refs []fileRef

	i := 0
	for i < len(text) {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r != '@' {
			i += size
			continue
		}
		// Require start of string or preceding whitespace so emails (a@b.com) never trigger.
		if i > 0 {
			prevRune, _ := utf8.DecodeLastRuneInString(text[:i])
			if !unicode.IsSpace(prevRune) {
				i += size
				continue
			}
		}

		rest := text[i+size:]
		if rest == "" {
			break
		}
		// @image: is handled by imageRefPattern.
		if strings.HasPrefix(rest, "image:") {
			i += size
			continue
		}

		var rawToken string
		var nextIdx int
		quoted := false
		if strings.HasPrefix(rest, `"`) {
			endQuote := strings.IndexAny(rest[1:], "\"\n")
			if endQuote >= 0 && rest[1+endQuote] == '"' {
				rawToken = rest[1 : 1+endQuote]
				nextIdx = i + size + 1 + endQuote + 1
				quoted = true
			}
		}
		if !quoted {
			end := len(rest)
			for j, cr := range rest {
				if unicode.IsSpace(cr) {
					end = j
					break
				}
			}
			rawToken = rest[:end]
			nextIdx = i + size + end
		}

		if rawToken == "" {
			i = nextIdx
			continue
		}

		display, resolved, info, consumed, ok := statMentionPath(baseDir, rawToken, !quoted)
		if !ok {
			i = nextIdx
			continue
		}
		if !quoted {
			i += size + consumed
		} else {
			i = nextIdx
		}
		cleanKey := filepath.Clean(resolved)
		if !info.IsDir() && mimeFromPath(resolved) != "" {
			if seenImages[cleanKey] {
				continue
			}
			if img, err := loadImageContent(resolved); err == nil {
				seenImages[cleanKey] = true
				imgs = append(imgs, img)
				continue
			}
		}

		if seenRefs[cleanKey] {
			continue
		}
		seenRefs[cleanKey] = true
		if display == "~" || strings.HasPrefix(display, "~/") || strings.HasPrefix(display, `~\`) {
			display = cleanKey
		}
		if info.IsDir() {
			trimmed := strings.TrimRight(display, `/\`)
			switch {
			case trimmed != "":
				display = trimmed
			case strings.HasPrefix(display, "/") || strings.HasPrefix(display, `\`):
				display = display[:1]
			default:
				display = "."
			}
		}
		refs = append(refs, fileRef{
			displayPath:  display,
			resolvedPath: cleanKey,
			isDir:        info.IsDir(),
		})
	}
	return imgs, refs
}

func statMentionPath(baseDir, raw string, allowTrimPunct bool) (display string, resolved string, info os.FileInfo, consumedBytes int, ok bool) {
	candidates := []string{raw}
	if allowTrimPunct {
		if trimmed := strings.TrimRight(raw, trailingMentionPunct); trimmed != "" && trimmed != raw {
			candidates = append(candidates, trimmed)
		}
		for idx, r := range raw {
			if idx > 0 && strings.ContainsRune(splitMentionDelimiters, r) {
				// Skip Windows drive colon (e.g. "C:/foo/bar.txt，next").
				if r == ':' && idx == 1 && isASCIIAlpha(raw[0]) {
					continue
				}
				candidates = append(candidates, raw[:idx])
				break
			}
		}
	}
	for _, cand := range candidates {
		target := resolvePromptPath(baseDir, cand)
		st, err := os.Stat(target)
		if err == nil {
			return cand, target, st, len(cand), true
		}
	}
	return "", "", nil, 0, false
}

func formatReferencedFilesHint(refs []fileRef) string {
	if len(refs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<referenced-files>\n")
	b.WriteString("The user explicitly referenced the following paths (use the `read` tool for files or `ls` for directories as needed):\n")
	for _, ref := range refs {
		if ref.isDir {
			b.WriteString("- dir: ")
			b.WriteString(ref.displayPath)
			if !strings.HasSuffix(ref.displayPath, "/") && !strings.HasSuffix(ref.displayPath, `\`) {
				b.WriteByte('/')
			}
			b.WriteByte('\n')
		} else {
			b.WriteString("- file: ")
			b.WriteString(ref.displayPath)
			b.WriteByte('\n')
		}
	}
	b.WriteString("</referenced-files>")
	return b.String()
}
