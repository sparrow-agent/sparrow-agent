package session

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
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
	ext := strings.ToLower(filepath.Ext(outPath))
	format := pubsession.FormatJSONL
	if ext == ".html" || ext == ".htm" {
		format = pubsession.FormatHTML
	}
	if err := s.writeExport(id, outPath, pubsession.ExportOptions{Format: format}); err != nil {
		return 0, err
	}
	return len(tr.Entries), nil
}

// Import reads a JSONL export at inPath and materializes it as a fresh session
// in the store, preserving all entry types/IDs/ParentIDs losslessly and inheriting Cwd.
func (s *Store) Import(inPath string, now time.Time) (SessionHeader, []Entry, error) {
	return s.importArchive(inPath, now, nil)
}

// ForkArchive imports only the selected branch, without first adding the
// whole archive to the user's session list.
func (s *Store) ForkArchive(path string, opts pubsession.ForkOptions) (SessionHeader, error) {
	h, _, err := s.importArchive(path, time.Now().UTC(), &opts)
	return h, err
}

func (s *Store) importArchive(inPath string, now time.Time, fork *pubsession.ForkOptions) (SessionHeader, []Entry, error) {
	info, err := os.Stat(inPath)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	if !info.Mode().IsRegular() {
		return SessionHeader{}, nil, fmt.Errorf("expected a regular transcript")
	}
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
		Version:    SchemaVersion,
		CreatedAt:  now,
		UpdatedAt:  now,
		Title:      srcHeader.Title,
		Connection: srcHeader.Connection, Protocol: srcHeader.Protocol, BaseURL: srcHeader.BaseURL,
		ActiveLeaf: srcHeader.ActiveLeaf, SelectedAt: srcHeader.SelectedAt,
		Cwd:            srcHeader.Cwd,
		Model:          srcHeader.Model,
		ModelAlias:     srcHeader.ModelAlias,
		Provider:       srcHeader.Provider,
		ThinkingLevel:  srcHeader.ThinkingLevel,
		SystemPrompt:   srcHeader.SystemPrompt,
		ActiveTools:    slices.Clone(srcHeader.ActiveTools),
		HasActiveTools: srcHeader.HasActiveTools || srcHeader.ActiveTools != nil,
		ParentSession:  srcHeader.ID,
	}

	if fork != nil {
		res, err := pubsession.ResolveBranchEntries(srcHeader, pubEntries, "")
		if err != nil {
			return SessionHeader{}, nil, err
		}
		pubEntries = res.Path
		newPubHeader.SelectedAt, newPubHeader.ActiveLeaf = "", ""
		if fork.Title != "" {
			newPubHeader.Title = fork.Title
		}
		newPubHeader.Cwd = fork.Cwd
		newPubHeader.ActiveTools, newPubHeader.HasActiveTools = res.ActiveTools, res.HasActiveTools
		if res.ActiveModel != srcHeader.Model || res.ActiveProvider != srcHeader.Provider || res.ActiveModelAlias != srcHeader.ModelAlias {
			newPubHeader.Connection, newPubHeader.Protocol, newPubHeader.BaseURL = "", "", ""
		}
		newPubHeader.Model, newPubHeader.Provider, newPubHeader.ModelAlias = res.ActiveModel, res.ActiveProvider, res.ActiveModelAlias
		newPubHeader.ThinkingLevel = res.ActiveThinkingLevel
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

// Write privately even when replacing an existing world-readable file.
// Rename only after a successful export so errors preserve the old file.
func (s *Store) writeExport(id, outPath string, opts pubsession.ExportOptions) error {
	f, err := os.CreateTemp(filepath.Dir(outPath), ".sparrow-export-*")
	if err != nil {
		return fmt.Errorf("session: create export %s: %w", outPath, err)
	}
	defer os.Remove(f.Name())
	if err := s.pub.Export(id, f, opts); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("session: finalize export %s: %w", outPath, err)
	}
	return os.Rename(f.Name(), outPath)
}
