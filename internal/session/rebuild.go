package session

import (
	"errors"
	"fmt"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

// SaveRebuild retains the old forest, including metadata and rewind anchors.
// Publish a fresh root branch and its model header in one atomic replacement.
func (s *Store) SaveRebuild(h SessionHeader, msgs agentcore.MessageList) ([]string, error) {
	if len(msgs) == 0 {
		return nil, fmt.Errorf("session: empty rebuilt context")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	header := toPubHeader(h)
	var entries []pubsession.Entry
	tr, err := s.pub.Get(h.ID)
	if err == nil {
		entries = tr.Entries
		header = tr.Header
		header.Model, header.Provider, header.ModelAlias = h.Model, h.Provider, h.ModelAlias
		header.UpdatedAt = h.UpdatedAt
	} else if !errors.Is(err, pubsession.ErrSessionNotFound) {
		return nil, err
	}
	ids := make([]string, 0, len(msgs))
	parent := ""
	for _, m := range msgs {
		id := pubsession.NewEntryID()
		entries = append(entries, messageToPubEntry(m, id, parent, h.UpdatedAt))
		ids = append(ids, id)
		parent = id
	}
	if err := s.pub.WriteTranscript(header, entries); err != nil {
		return nil, err
	}
	return ids, nil
}
