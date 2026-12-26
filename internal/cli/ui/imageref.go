// This file implements the local-image input syntax for prompts (US-010/#126).
// A prompt may reference local image files with either `@image:<path>` or the
// Markdown image form `![alt](<path>)`. Each reference is read from disk,
// base64-encoded, and attached to the user message as an agentcore.ImageContent
// block so a multimodal model can see it. The remaining (non-reference) text is
// kept as a TextContent block. References that cannot be read are reported as an
// error rather than silently dropped, so the user knows the image was not sent.
package ui

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

// imageRefPattern matches the two supported image-reference syntaxes:
//   - @image:<path>              (path runs to the next whitespace)
//   - ![alt](<path>)             (Markdown image; alt text is ignored)
//
// The path in the Markdown form may contain spaces; the @image form may not
// (whitespace terminates it), matching the convention that @image is a bare
// token while the Markdown form is explicitly delimited by parentheses.
var imageRefPattern = regexp.MustCompile(`!\[[^\]]*\]\(([^)]+)\)|@image:(\S+)`)

// ReferencedPath describes a file or directory explicitly referenced via @path
// in a user prompt, with Path cleaned and resolved to the target filesystem path.
type ReferencedPath struct {
	Path  string
	IsDir bool
}

// BuildUserContent turns a raw prompt line into a content list. When the prompt
// contains no image or @file references it returns a single TextContent (the
// common case). Otherwise it returns the interleaved text and image blocks,
// reading and base64-encoding each referenced image file and appending a
// lightweight <referenced-files> hint for referenced non-image files/dirs.
// Relative paths are resolved against the process working directory.
func BuildUserContent(prompt string) (agentcore.ContentList, error) {
	content, _, err := BuildUserContentWithRefs(prompt, "")
	return content, err
}

// BuildUserContentInDir is like BuildUserContent, resolving relative image and
// @path references against baseDir (or the current working directory when
// baseDir is empty).
func BuildUserContentInDir(prompt, baseDir string) (agentcore.ContentList, error) {
	content, _, err := BuildUserContentWithRefs(prompt, baseDir)
	return content, err
}

// BuildUserContentWithRefs is like BuildUserContentInDir and also returns the
// deduplicated resolved paths of non-image @path references so callers can grant
// read-only tool access to explicitly referenced paths outside the workspace.
func BuildUserContentWithRefs(prompt, baseDir string) (agentcore.ContentList, []ReferencedPath, error) {
	locs := imageRefPattern.FindAllStringSubmatchIndex(prompt, -1)
	seenImages := make(map[string]bool)
	seenRefs := make(map[string]bool)

	if len(locs) == 0 {
		imgs, refs := resolveFileMentions(prompt, baseDir, seenImages, seenRefs)
		if len(imgs) == 0 && len(refs) == 0 {
			return agentcore.ContentList{agentcore.NewTextContent(prompt)}, nil, nil
		}
		text := prompt
		if hint := formatReferencedFilesHint(refs); hint != "" {
			if strings.TrimSpace(text) != "" {
				text += "\n\n" + hint
			} else {
				text = hint
			}
		}
		content := agentcore.ContentList{agentcore.NewTextContent(text)}
		for _, img := range imgs {
			content = append(content, img)
		}
		return content, toReferencedPaths(refs), nil
	}

	var fileRefs []fileRef
	var content agentcore.ContentList
	// addText appends a text block for the given [lo,hi) slice of prompt,
	// scanning it for @path mentions (attaching images and collecting non-image
	// file/dir hints), trimming surrounding whitespace and skipping empties.
	addText := func(lo, hi int) {
		if lo >= hi {
			return
		}
		seg := strings.TrimSpace(prompt[lo:hi])
		if seg == "" {
			return
		}
		imgs, refs := resolveFileMentions(seg, baseDir, seenImages, seenRefs)
		content = append(content, agentcore.NewTextContent(seg))
		for _, img := range imgs {
			content = append(content, img)
		}
		fileRefs = append(fileRefs, refs...)
	}

	prev := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]

		// Group 1 is the Markdown path; group 2 is the @image path. Exactly one
		// is set per match.
		var path string
		if loc[2] >= 0 {
			path = prompt[loc[2]:loc[3]]
		} else if loc[4] >= 0 {
			path = prompt[loc[4]:loc[5]]
		}
		path = strings.TrimSpace(path)
		// Leave network and inline references in the surrounding text block.
		lower := strings.ToLower(strings.TrimPrefix(path, "<"))
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "//") {
			continue
		}
		addText(prev, start)
		resolved := resolvePromptPath(baseDir, path)
		img, err := loadImageContent(resolved)
		if err != nil {
			return nil, nil, err
		}
		seenImages[filepath.Clean(resolved)] = true
		content = append(content, img)
		prev = end
	}
	addText(prev, len(prompt))

	if hint := formatReferencedFilesHint(fileRefs); hint != "" {
		appended := false
		for i := len(content) - 1; i >= 0; i-- {
			if tc, ok := content[i].(agentcore.TextContent); ok {
				content[i] = agentcore.NewTextContent(tc.Text + "\n\n" + hint)
				appended = true
				break
			}
		}
		if !appended {
			content = append(content, agentcore.NewTextContent(hint))
		}
	}

	if len(content) == 0 {
		content = agentcore.ContentList{agentcore.NewTextContent("")}
	}
	return content, toReferencedPaths(fileRefs), nil
}

func toReferencedPaths(refs []fileRef) []ReferencedPath {
	if len(refs) == 0 {
		return nil
	}
	out := make([]ReferencedPath, len(refs))
	for i, ref := range refs {
		out[i] = ReferencedPath{
			Path:  ref.resolvedPath,
			IsDir: ref.isDir,
		}
	}
	return out
}

func resolvePromptPath(baseDir, p string) string {
	p = expandHomePath(p)
	if baseDir == "" || p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(baseDir, p)
}

const maxLocalImageBytes = 20 << 20

// loadImageContent reads an image file and returns an ImageContent with the
// data base64-encoded and the mime type sniffed from the file extension (with a
// content-sniff fallback). It errors if the file cannot be read or is not a
// recognizable image type.
func loadImageContent(path string) (agentcore.ImageContent, error) {
	info, err := os.Stat(path)
	if err != nil {
		return agentcore.ImageContent{}, fmt.Errorf("read image %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return agentcore.ImageContent{}, fmt.Errorf("image %q is not a regular file", path)
	}
	tooLarge := func() error { return fmt.Errorf("image %q exceeds %d bytes", path, maxLocalImageBytes) }
	if info.Size() > maxLocalImageBytes {
		return agentcore.ImageContent{}, tooLarge()
	}
	f, err := os.Open(path)
	if err != nil {
		return agentcore.ImageContent{}, fmt.Errorf("read image %q: %w", path, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxLocalImageBytes+1))
	if len(data) > maxLocalImageBytes {
		return agentcore.ImageContent{}, tooLarge()
	}
	if err != nil {
		return agentcore.ImageContent{}, fmt.Errorf("read image %q: %w", path, err)
	}
	mime := mimeFromPath(path)
	if mime == "" {
		// Fall back to content sniffing when the extension is unknown.
		mime = http.DetectContentType(data)
	}
	if !strings.HasPrefix(mime, "image/") {
		return agentcore.ImageContent{}, fmt.Errorf("%q is not a recognized image (detected %q)", path, mime)
	}
	enc := base64.StdEncoding.EncodeToString(data)
	return agentcore.NewImageContent(enc, mime), nil
}

// mimeFromPath maps a file extension to an image mime type. It returns "" for
// unknown extensions so the caller can fall back to content sniffing.
func mimeFromPath(path string) string {
	lower := strings.ToLower(path)
	switch {
	case strings.HasSuffix(lower, ".png"):
		return "image/png"
	case strings.HasSuffix(lower, ".jpg"), strings.HasSuffix(lower, ".jpeg"):
		return "image/jpeg"
	case strings.HasSuffix(lower, ".gif"):
		return "image/gif"
	case strings.HasSuffix(lower, ".webp"):
		return "image/webp"
	default:
		return ""
	}
}
