package session

import (
	"io"

	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

// WriteHTML writes a self-contained offline HTML transcript of the session.
func WriteHTML(w io.Writer, header SessionHeader, entries []Entry) error {
	pubEntries := make([]pubsession.Entry, len(entries))
	for i, e := range entries {
		pubEntries[i] = toPubEntry(e)
	}
	return pubsession.WriteHTML(w, toPubHeader(header), pubEntries, pubsession.ExportOptions{
		Format:              pubsession.FormatHTML,
		IncludeSystemPrompt: false,
	})
}
