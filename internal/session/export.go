package session

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

// WriteJSONL writes header + entries as JSONL in the store's on-disk schema.
func WriteJSONL(w io.Writer, header SessionHeader, entries []Entry) error {
	pubEntries := make([]pubsession.Entry, len(entries))
	for i, e := range entries {
		pubEntries[i] = toPubEntry(e)
	}
	return pubsession.WriteJSONL(w, toPubHeader(header), pubEntries)
}

// ReadJSONL decodes a JSONL export into a header and message-bearing entries,
// migrating older schemas transparently and reparenting past non-message v4 entries.
func ReadJSONL(r io.Reader) (SessionHeader, []Entry, error) {
	ph, pes, err := pubsession.ReadJSONL(r)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	return fromPubHeader(ph), filterAndReparentMessageEntries(pes), nil
}

// Export writes the session identified by id to outPath.
func (s *Store) Export(id, outPath string) (int, error) {
	tr, err := s.pub.Get(id)
	if err != nil {
		return 0, err
	}
	f, err := os.Create(outPath)
	if err != nil {
		return 0, fmt.Errorf("session: create export %s: %w", outPath, err)
	}
	defer f.Close()

	ext := strings.ToLower(filepath.Ext(outPath))
	format := pubsession.FormatJSONL
	if ext == ".html" || ext == ".htm" {
		format = pubsession.FormatHTML
	}
	if err := s.pub.Export(id, f, pubsession.ExportOptions{Format: format}); err != nil {
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, fmt.Errorf("session: finalize export %s: %w", outPath, err)
	}
	return len(tr.Entries), nil
}

// Import reads a JSONL export at inPath and materializes it as a fresh session
// in the store, preserving all entry types/IDs/ParentIDs losslessly and inheriting Cwd.
func (s *Store) Import(inPath string, now time.Time) (SessionHeader, []Entry, error) {
	f, err := os.Open(inPath)
	if err != nil {
		return SessionHeader{}, nil, fmt.Errorf("session: open import %s: %w", inPath, err)
	}
	defer f.Close()
	srcHeader, pubEntries, err := pubsession.ReadJSONL(f)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	for i := range pubEntries {
		if pubEntries[i].ID == "" {
			pubEntries[i].ID = pubsession.NewEntryID()
		}
		if pubEntries[i].Timestamp.IsZero() {
			pubEntries[i].Timestamp = now
		}
	}
	newPubHeader := pubsession.Header{
		Version:       SchemaVersion,
		CreatedAt:     now,
		UpdatedAt:     now,
		Title:         srcHeader.Title,
		Cwd:           srcHeader.Cwd,
		Model:         srcHeader.Model,
		ModelAlias:    srcHeader.ModelAlias,
		Provider:      srcHeader.Provider,
		ThinkingLevel: srcHeader.ThinkingLevel,
		SystemPrompt:  srcHeader.SystemPrompt,
		ParentSession: srcHeader.ID,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	created, err := s.pub.Create(newPubHeader)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	if len(pubEntries) > 0 {
		if err := s.pub.WriteTranscript(created, pubEntries); err != nil {
			_ = s.pub.Delete(created.ID)
			return SessionHeader{}, nil, err
		}
	}
	return fromPubHeader(created), filterAndReparentMessageEntries(pubEntries), nil
}
