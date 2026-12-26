package session

import (
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
)

type memSession struct {
	header  Header
	entries []Entry
}

// MemoryStore is a goroutine-safe in-memory Store implementation that performs
// deep copies on read and write for complete caller isolation.
type MemoryStore struct {
	mu       sync.RWMutex
	sessions map[string]*memSession
}

// NewMemoryStore constructs an empty in-memory Store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		sessions: make(map[string]*memSession),
	}
}

// Create initializes a new session in memory.
func (s *MemoryStore) Create(header Header) (Header, error) {
	now := time.Now().UTC()

	s.mu.Lock()
	defer s.mu.Unlock()

	if header.ID == "" {
		header.ID = s.allocateUniqueIDLocked(now)
	} else if err := validateSessionID(header.ID); err != nil {
		return Header{}, err
	}
	if _, exists := s.sessions[header.ID]; exists {
		return Header{}, fmt.Errorf("%w: %s", ErrSessionExists, header.ID)
	}
	if header.CreatedAt.IsZero() {
		header.CreatedAt = now
	}
	if header.UpdatedAt.IsZero() {
		header.UpdatedAt = header.CreatedAt
	}
	header.Version = SchemaVersion

	h := cloneHeader(header)
	s.sessions[header.ID] = &memSession{header: h}
	return cloneHeader(h), nil
}

func (s *MemoryStore) allocateUniqueIDLocked(now time.Time) string {
	for i := 0; i < 1000; i++ {
		cand := NewID(now.Add(time.Duration(i) * time.Microsecond))
		if _, exists := s.sessions[cand]; !exists {
			return cand
		}
	}
	return NewID(now) + "-" + NewEntryID()
}

// Append appends entries to an existing in-memory session.
func (s *MemoryStore) Append(id string, entries ...Entry) ([]Entry, error) {
	if err := validateSessionID(id); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		s.mu.RLock()
		_, exists := s.sessions[id]
		s.mu.RUnlock()
		if !exists {
			return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, id)
		}
		return nil, nil
	}

	prepared, _, err := prepareAppendBatch(entries)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	ms, exists := s.sessions[id]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, id)
	}
	if ms.header.Version < SchemaVersion {
		ms.header.Version = SchemaVersion
	}
	ms.entries = append(ms.entries, cloneEntries(prepared)...)
	return cloneEntries(prepared), nil
}

// List returns session summaries sorted by UpdatedAt descending.
func (s *MemoryStore) List(filter ListFilter) ([]Summary, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	filterCwd := ""
	if filter.Cwd != "" && !filter.IncludeAll {
		filterCwd = normalizeCwd(filter.Cwd)
	}

	var out []Summary
	for _, ms := range s.sessions {
		sum := deriveSummary(ms.header, ms.entries, time.Time{})
		if filterCwd != "" && normalizeCwd(sum.Cwd) != filterCwd {
			continue
		}
		out = append(out, sum)
	}

	sortSummariesDesc(out)

	if filter.Offset > 0 {
		if filter.Offset >= len(out) {
			return nil, nil
		}
		out = out[filter.Offset:]
	}
	if filter.Limit > 0 && filter.Limit < len(out) {
		out = out[:filter.Limit]
	}
	return out, nil
}

// Get returns a deep copy of the session transcript.
func (s *MemoryStore) Get(id string) (*Transcript, error) {
	if err := validateSessionID(id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	ms, exists := s.sessions[id]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, id)
	}
	leafID := activeLeaf(ms.header, ms.entries)
	return &Transcript{
		Header:  cloneHeader(ms.header),
		Entries: cloneEntries(ms.entries),
		LeafID:  leafID,
	}, nil
}

// Delete removes session id from memory.
func (s *MemoryStore) Delete(id string) error {
	if err := validateSessionID(id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.sessions[id]; !exists {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, id)
	}
	delete(s.sessions, id)
	return nil
}

// UpdateHeader atomically mutates the stored header under lock.
func (s *MemoryStore) UpdateHeader(id string, mutate func(*Header) error) error {
	if err := validateSessionID(id); err != nil {
		return err
	}
	if mutate == nil {
		return fmt.Errorf("session: mutate func must not be nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	ms, exists := s.sessions[id]
	if !exists {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, id)
	}
	h := cloneHeader(ms.header)
	if err := mutate(&h); err != nil {
		return err
	}
	h.ID = id
	h.Version = SchemaVersion
	ms.header = cloneHeader(h)
	return nil
}

// UpdateTitle updates the title of session id.
func (s *MemoryStore) UpdateTitle(id, title string) error {
	return UpdateTitle(s, id, title)
}

// Fork creates a new independent session from sessionID at fromEntryID.
func (s *MemoryStore) Fork(sessionID, fromEntryID string, opts ForkOptions) (*Summary, error) {
	if err := validateSessionID(sessionID); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	ms, exists := s.sessions[sessionID]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}

	var copied []Entry
	activeModel := ms.header.Model
	activeModelAlias := ms.header.ModelAlias
	activeProvider := ms.header.Provider
	activeTools := ms.header.ActiveTools
	hasActiveTools := ms.header.HasActiveTools || activeTools != nil
	activeThinking := ms.header.ThinkingLevel
	if fromEntryID != "" {
		res, err := ResolveBranchEntries(ms.header, ms.entries, fromEntryID)
		if err != nil {
			return nil, err
		}
		copied = res.Path
		activeTools, hasActiveTools = res.ActiveTools, res.HasActiveTools
		activeModel = res.ActiveModel
		activeModelAlias = res.ActiveModelAlias
		activeProvider = res.ActiveProvider
		activeThinking = res.ActiveThinkingLevel
	}

	now := time.Now().UTC()
	newID := s.allocateUniqueIDLocked(now)
	cwd := opts.Cwd
	if cwd == "" {
		cwd = ms.header.Cwd
	}
	title := opts.Title
	if title == "" {
		title = ms.header.Title
	}
	newHeader := Header{
		Version:        SchemaVersion,
		ID:             newID,
		CreatedAt:      now,
		UpdatedAt:      now,
		Title:          title,
		Cwd:            cwd,
		Model:          activeModel,
		ModelAlias:     activeModelAlias,
		Provider:       activeProvider,
		ThinkingLevel:  activeThinking,
		SystemPrompt:   ms.header.SystemPrompt,
		ActiveTools:    slices.Clone(activeTools),
		HasActiveTools: hasActiveTools,
		ParentSession:  sessionID,
	}
	if activeModel == ms.header.Model && activeProvider == ms.header.Provider && activeModelAlias == ms.header.ModelAlias {
		newHeader.Connection, newHeader.BaseURL, newHeader.Protocol = ms.header.Connection, ms.header.BaseURL, ms.header.Protocol
	}
	copied = cloneEntries(copied)
	s.sessions[newID] = &memSession{
		header:  newHeader,
		entries: copied,
	}
	sum := deriveSummary(newHeader, copied, time.Time{})
	return &sum, nil
}

// ResolveBranch resolves the branch ending at leafEntryID for sessionID.
func (s *MemoryStore) ResolveBranch(sessionID, leafEntryID string) (*BranchResolution, error) {
	tr, err := s.Get(sessionID)
	if err != nil {
		return nil, err
	}
	return ResolveBranchEntries(tr.Header, tr.Entries, leafEntryID)
}

// Export renders session id into w according to opts.
func (s *MemoryStore) Export(id string, w io.Writer, opts ExportOptions) error {
	if err := validateExportOptions(opts); err != nil {
		return err
	}
	tr, err := s.Get(id)
	if err != nil {
		return err
	}
	return exportTranscript(tr, w, opts)
}
