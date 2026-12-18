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

// ReadJSONL decodes a JSONL export into a header and entries, migrating older
// schemas transparently.
func ReadJSONL(r io.Reader) (SessionHeader, []Entry, error) {
	ph, pes, err := pubsession.ReadJSONL(r)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	entries := make([]Entry, len(pes))
	for i, pe := range pes {
		entries[i] = fromPubEntry(pe)
	}
	return fromPubHeader(ph), entries, nil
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
// in the store, preserving entry IDs/ParentIDs and inheriting Cwd.
func (s *Store) Import(inPath string, now time.Time) (SessionHeader, []Entry, error) {
	f, err := os.Open(inPath)
	if err != nil {
		return SessionHeader{}, nil, fmt.Errorf("session: open import %s: %w", inPath, err)
	}
	defer f.Close()
	srcHeader, entries, err := ReadJSONL(f)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	newHeader := SessionHeader{
		Version:       SchemaVersion,
		ID:            NewID(now),
		CreatedAt:     now,
		UpdatedAt:     now,
		Model:         srcHeader.Model,
		Provider:      srcHeader.Provider,
		SystemPrompt:  srcHeader.SystemPrompt,
		ParentSession: srcHeader.ID,
		Cwd:           srcHeader.Cwd,
	}
	if err := s.SaveEntries(newHeader, entries); err != nil {
		return SessionHeader{}, nil, err
	}
	return newHeader, entries, nil
}
