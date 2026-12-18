package session

import (
	"fmt"
	"io"
	"os"
	"strings"

	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

const redactPlaceholder = "[REDACTED]"

// RedactText strips credential-shaped substrings, returning shareable text.
func RedactText(s string) string {
	return pubsession.RedactText(s)
}

// ShareOptions controls one shareable export.
type ShareOptions struct {
	Redact              bool
	IncludeSystemPrompt bool
}

// WriteMarkdown renders header + entries as a shareable Markdown transcript.
func WriteMarkdown(w io.Writer, header SessionHeader, entries []Entry, opts ShareOptions) error {
	pubEntries := make([]pubsession.Entry, len(entries))
	for i, e := range entries {
		pubEntries[i] = toPubEntry(e)
	}
	return pubsession.WriteMarkdown(w, toPubHeader(header), pubEntries, pubsession.ExportOptions{
		Format:              pubsession.FormatMarkdown,
		Redact:              opts.Redact,
		IncludeSystemPrompt: opts.IncludeSystemPrompt,
	})
}

// ExportShare writes the session identified by id to outPath in the share format.
func (s *Store) ExportShare(id, outPath, format string, opts ShareOptions) (int, error) {
	tr, err := s.pub.Get(id)
	if err != nil {
		return 0, err
	}

	normalized := strings.ToLower(strings.TrimPrefix(format, "."))
	var pubFormat pubsession.ExportFormat
	switch normalized {
	case "md", "markdown":
		pubFormat = pubsession.FormatMarkdown
	case "json", "jsonl":
		if opts.Redact {
			return 0, fmt.Errorf("redaction does not apply to the lossless JSONL export; use --no-redact for a resumable archive or the md format for sharing")
		}
		pubFormat = pubsession.FormatJSONL
	case "html", "htm":
		pubFormat = pubsession.FormatHTML
	default:
		return 0, fmt.Errorf("unknown share format %q (want md, json, or html)", format)
	}

	f, err := os.Create(outPath)
	if err != nil {
		return 0, fmt.Errorf("session: create share export %s: %w", outPath, err)
	}
	defer f.Close()

	if err := s.pub.Export(id, f, pubsession.ExportOptions{
		Format:              pubFormat,
		Redact:              opts.Redact,
		IncludeSystemPrompt: opts.IncludeSystemPrompt,
	}); err != nil {
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, fmt.Errorf("session: close share export %s: %w", outPath, err)
	}
	return len(tr.Entries), nil
}

// ExportFormatFromPath infers a share format from an output path's extension.
func ExportFormatFromPath(outPath string) string {
	switch pubsession.ExportFormatFromPath(outPath) {
	case pubsession.FormatHTML:
		return "html"
	case pubsession.FormatJSON, pubsession.FormatJSONL:
		return "json"
	default:
		return "md"
	}
}
