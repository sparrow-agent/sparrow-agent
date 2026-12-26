// Package session implements local JSONL session persistence and resume
// (US-024, #43) as a thin internal adapter over the public session SDK package.
package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

// SchemaVersion is the current session file schema version (Schema v4).
// Legacy v1, v2, and v3 files remain readable and are transparently migrated.
const SchemaVersion = pubsession.SchemaVersion

// SessionHeader is the first line of a session file: schema version plus the
// metadata needed to list and resume a session without reading its messages.
type SessionHeader struct {
	Version          int       `json:"version"`
	ID               string    `json:"id"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
	Title            string    `json:"title,omitempty"`
	Model            string    `json:"model,omitempty"`
	ModelAlias       string    `json:"modelAlias,omitempty"`
	Connection       string    `json:"connection,omitempty"`
	Protocol         string    `json:"protocol,omitempty"`
	BaseURL          string    `json:"baseUrl,omitempty"`
	Provider         string    `json:"provider,omitempty"`
	ThinkingLevel    string    `json:"thinkingLevel,omitempty"`
	SystemPrompt     string    `json:"systemPrompt,omitempty"`
	ActiveTools      []string  `json:"activeTools,omitempty"`
	HasActiveTools   bool      `json:"hasActiveTools,omitempty"`
	ParentSession    string    `json:"parentSession,omitempty"`
	Cwd              string    `json:"cwd,omitempty"`
	ContextFrom      string    `json:"contextFrom,omitempty"`
	ContextWatermark int       `json:"contextWatermark,omitempty"`
}

// Entry wraps one persisted entry with tree metadata (ID, ParentID, Timestamp).
// For message and compaction entries, Message holds the converted
// agentcore.Message. Non-message v4 entries (model_change, branch_summary,
// usage, etc.) preserve their original public entry in pub so round-trips do
// not lose tree nodes.
type Entry struct {
	ID        string
	ParentID  string
	Timestamp time.Time
	Type      pubsession.EntryType
	Message   agentcore.Message

	pub *pubsession.Entry
}

type entryWire struct {
	ID        string          `json:"id"`
	ParentID  string          `json:"parentId,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
	Message   json.RawMessage `json:"message"`
}

// MarshalJSON encodes Entry in JSONL form.
func (e Entry) MarshalJSON() ([]byte, error) {
	if e.Message == nil && e.pub != nil {
		return json.Marshal(*e.pub)
	}
	mb, err := json.Marshal(e.Message)
	if err != nil {
		return nil, fmt.Errorf("session: encode entry message: %w", err)
	}
	return json.Marshal(entryWire{ID: e.ID, ParentID: e.ParentID, Timestamp: e.Timestamp, Message: mb})
}

// UnmarshalJSON decodes an entry line into Entry.
func (e *Entry) UnmarshalJSON(data []byte) error {
	var probe struct {
		Type pubsession.EntryType `json:"type,omitempty"`
	}
	if err := json.Unmarshal(data, &probe); err == nil && probe.Type != "" {
		var pe pubsession.Entry
		if err := json.Unmarshal(data, &pe); err != nil {
			return err
		}
		*e = fromPubEntry(pe)
		return nil
	}

	var w entryWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	e.ID = w.ID
	e.ParentID = w.ParentID
	e.Timestamp = w.Timestamp
	if len(w.Message) == 0 {
		return fmt.Errorf("session: entry missing message")
	}
	var one agentcore.MessageList
	if err := json.Unmarshal([]byte("["+string(w.Message)+"]"), &one); err != nil {
		return fmt.Errorf("session: decode entry message: %w", err)
	}
	if len(one) != 1 {
		return fmt.Errorf("session: entry decoded to %d messages, want 1", len(one))
	}
	e.Message = one[0]
	if one[0].Role() == agentcore.RoleCompaction {
		e.Type = pubsession.EntryTypeCompaction
	} else {
		e.Type = pubsession.EntryTypeMessage
	}
	return nil
}

// PathToLeaf walks the ParentID chain from leafID back to its root and returns
// the entries in root -> leaf order.
func PathToLeaf(entries []Entry, leafID string) []Entry {
	if leafID == "" {
		return nil
	}
	byID := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}
	var rev []Entry
	seen := make(map[string]bool, len(entries))
	for id := leafID; id != ""; {
		e, ok := byID[id]
		if !ok || seen[id] {
			break
		}
		seen[id] = true
		rev = append(rev, e)
		id = e.ParentID
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// FileName returns the on-disk file name for a session id (id + ".jsonl").
func FileName(id string) string { return pubsession.FileName(id) }

// TreeLine pairs one entry with its rendered display line for /tree.
type TreeLine struct {
	Entry Entry
	Text  string
}

// RenderTreeLines renders the entry forest as human-readable lines for a pure
// line REPL.
func RenderTreeLines(entries []Entry, leafID string) []TreeLine {
	present := make(map[string]bool, len(entries))
	for _, e := range entries {
		present[e.ID] = true
	}
	childrenOf := make(map[string][]Entry, len(entries))
	var roots []Entry
	for _, e := range entries {
		if e.ParentID == "" || !present[e.ParentID] {
			roots = append(roots, e)
		} else {
			childrenOf[e.ParentID] = append(childrenOf[e.ParentID], e)
		}
	}
	sortEntries(roots)
	for k := range childrenOf {
		sortEntries(childrenOf[k])
	}

	visited := make(map[string]bool, len(entries))
	var lines []TreeLine
	var walk func(e Entry, prefix string, isRoot, isLast bool)
	walk = func(e Entry, prefix string, isRoot, isLast bool) {
		if visited[e.ID] {
			return
		}
		visited[e.ID] = true
		connector := ""
		if !isRoot {
			if isLast {
				connector = "└─ "
			} else {
				connector = "├─ "
			}
		}
		marker := ""
		if e.ID == leafID {
			marker = "  ← current"
		}
		lines = append(lines, TreeLine{Entry: e, Text: prefix + connector + entrySummary(e) + marker})

		childPrefix := prefix
		if !isRoot && len(prefix) < 256 {
			if isLast {
				childPrefix += "   "
			} else {
				childPrefix += "│  "
			}
		}
		kids := childrenOf[e.ID]
		for i, k := range kids {
			walk(k, childPrefix, false, i == len(kids)-1)
		}
	}
	for i, r := range roots {
		walk(r, "", true, i == len(roots)-1)
	}
	// A component consisting only of a cycle has no natural root.
	for _, e := range entries {
		if !visited[e.ID] {
			walk(e, "", true, true)
		}
	}
	return lines
}

func sortEntries(es []Entry) {
	sort.SliceStable(es, func(i, j int) bool {
		if !es[i].Timestamp.Equal(es[j].Timestamp) {
			return es[i].Timestamp.Before(es[j].Timestamp)
		}
		return es[i].ID < es[j].ID
	})
}

func entrySummary(e Entry) string {
	if e.Type == pubsession.EntryTypeBranchSummary && e.pub != nil && e.pub.BranchSummary != nil {
		return "branch summary: " + treeOneLine(e.pub.BranchSummary.Summary)
	}
	switch m := e.Message.(type) {
	case agentcore.UserMessage:
		return "user: " + treeOneLine(agentcore.ContentToText(m.Content))
	case agentcore.AssistantMessage:
		text := treeOneLine(agentcore.ContentToText(m.Content))
		calls := m.ToolCalls()
		if len(calls) > 0 {
			names := make([]string, len(calls))
			for i, c := range calls {
				names[i] = c.Name
			}
			tools := "[→ " + strings.Join(names, ", ") + "]"
			if text != "" {
				return "assistant: " + text + " " + tools
			}
			return "assistant " + tools
		}
		return "assistant: " + text
	case agentcore.ToolResultMessage:
		return "tool result: " + treeOneLine(agentcore.ContentToText(m.Content))
	case agentcore.CompactionMessage:
		return "compaction: " + treeOneLine(m.Summary)
	}
	if e.pub != nil {
		switch e.pub.Type {
		case pubsession.EntryTypeBranchSummary:
			if e.pub.BranchSummary != nil {
				return "branch summary: " + treeOneLine(e.pub.BranchSummary.Summary)
			}
		case pubsession.EntryTypeModelChange:
			if e.pub.ModelChange != nil {
				return "model: " + e.pub.ModelChange.Model
			}
		case pubsession.EntryTypeThinkingLevelChange:
			if e.pub.ThinkingLevelChange != nil {
				return "thinking: " + e.pub.ThinkingLevelChange.Level
			}
		case pubsession.EntryTypeUsage:
			return "usage"
		case pubsession.EntryTypeContextEdit:
			return "context edit"
		case pubsession.EntryTypeCustom:
			if e.pub.Custom != nil {
				return "custom: " + e.pub.Custom.CustomType
			}
		}
	}
	if e.Type != "" {
		return string(e.Type)
	}
	return "entry"
}

func treeOneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i] + " …"
	}
	const max = 72
	count := 0
	for i := range s {
		if count == max {
			return s[:i] + " …"
		}
		count++
	}
	return s
}

// NewID returns a time-ordered session id.
func NewID(now time.Time) string {
	return pubsession.NewID(now)
}

// Store persists sessions as JSONL files by adapting the public session.FileStore.
type Store struct {
	pub *pubsession.FileStore
	mu  sync.Mutex
}

// NewStore returns a Store rooted at dir, creating the directory if needed.
func NewStore(dir string) (*Store, error) {
	fs, err := pubsession.NewFileStore(dir)
	if err != nil {
		return nil, err
	}
	return &Store{pub: fs}, nil
}

// Dir returns the store's root directory.
func (s *Store) Dir() string { return s.pub.Dir() }

// Create atomically claims a new, explicitly named session.
func (s *Store) Create(h SessionHeader) error { _, err := s.pub.Create(toPubHeader(h)); return err }

// Public returns the underlying public *session.FileStore.
func (s *Store) Public() *pubsession.FileStore { return s.pub }

// Save writes header and messages to a fresh session file, overwriting any
// existing file for the same id.
func (s *Store) Save(header SessionHeader, messages agentcore.MessageList) error {
	if header.ID == "" {
		return fmt.Errorf("session: header ID must not be empty")
	}
	ts := header.UpdatedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	pubEntries := make([]pubsession.Entry, 0, len(messages))
	parentID := ""
	for _, m := range messages {
		pe := messageToPubEntry(m, pubsession.NewEntryID(), parentID, ts)
		pubEntries = append(pubEntries, pe)
		parentID = pe.ID
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pub.WriteTranscript(toPubHeader(header), pubEntries)
}

// SaveEntries writes header plus the given entries verbatim, preserving their
// IDs and ParentIDs, atomically overwriting any existing file for header.ID.
func (s *Store) SaveEntries(header SessionHeader, entries []Entry) error {
	if header.ID == "" {
		return fmt.Errorf("session: header ID must not be empty")
	}
	now := header.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	pubEntries := make([]pubsession.Entry, 0, len(entries))
	for _, e := range entries {
		pe := toPubEntry(e)
		if pe.ID == "" {
			pe.ID = pubsession.NewEntryID()
		}
		if pe.Timestamp.IsZero() {
			pe.Timestamp = now
		}
		pubEntries = append(pubEntries, pe)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pub.WriteTranscript(toPubHeader(header), pubEntries)
}

// Load reads a session file and returns its header and active-branch messages.
func (s *Store) Load(id string) (SessionHeader, agentcore.MessageList, error) {
	h, msgs, _, err := s.LoadActiveBranch(id, "")
	return h, msgs, err
}

// LoadEntries reads a session file and returns its header plus message-bearing
// tree entries (guaranteeing non-nil Message on every returned Entry and
// reparenting past skipped v4 metadata entries).
func (s *Store) LoadEntries(id string) (SessionHeader, []Entry, error) {
	tr, err := s.pub.Get(id)
	if err != nil {
		return SessionHeader{}, nil, wrapNotFound(err)
	}
	return headerWithEffectiveUpdatedAt(tr.Header, tr.Entries), filterAndReparentMessageEntries(tr.Entries), nil
}

func headerWithEffectiveUpdatedAt(ph pubsession.Header, entries []pubsession.Entry) SessionHeader {
	h := fromPubHeader(ph)
	for _, e := range entries {
		if e.Timestamp.After(h.UpdatedAt) {
			h.UpdatedAt = e.Timestamp
		}
	}
	return h
}

func filterAndReparentMessageEntries(pubEntries []pubsession.Entry) []Entry {
	parentOf := make(map[string]string, len(pubEntries))
	isMsg := make(map[string]bool, len(pubEntries))
	for _, pe := range pubEntries {
		parentOf[pe.ID] = pe.ParentID
		if _, ok := pubEntryToMessage(pe); ok {
			isMsg[pe.ID] = true
		}
	}

	out := make([]Entry, 0, len(pubEntries))
	for _, pe := range pubEntries {
		if !isMsg[pe.ID] {
			continue
		}
		e := fromPubEntry(pe)
		p := pe.ParentID
		seen := map[string]bool{pe.ID: true}
		for p != "" && !isMsg[p] {
			if seen[p] {
				p = ""
				break
			}
			seen[p] = true
			next, ok := parentOf[p]
			if !ok {
				break
			}
			p = next
		}
		e.ParentID = p
		out = append(out, e)
	}
	return out
}

// LoadActiveBranch loads a session's header and resolves the active branch
// context ending at leafID (or the latest leaf when leafID == "").
func (s *Store) LoadActiveBranch(id, leafID string) (SessionHeader, agentcore.MessageList, string, error) {
	h, msgs, _, resolvedLeaf, err := s.LoadActiveBranchWithIDs(id, leafID)
	return h, msgs, resolvedLeaf, err
}

// LoadActiveBranchWithIDs loads a session's header and resolves the active branch
// context ending at leafID, returning aligned messages and their corresponding
// persisted entry IDs plus the resolved leaf ID.
func (s *Store) LoadActiveBranchWithIDs(id, leafID string) (SessionHeader, agentcore.MessageList, []string, string, error) {
	tr, err := s.pub.Get(id)
	if err != nil {
		return SessionHeader{}, nil, nil, "", wrapNotFound(err)
	}
	res, err := pubsession.ResolveBranchEntries(tr.Header, tr.Entries, leafID)
	if err != nil {
		return SessionHeader{}, nil, nil, "", err
	}
	msgs, ids := PubEntriesToMessages(res.ContextEntries)
	h := headerWithEffectiveUpdatedAt(tr.Header, tr.Entries)
	if res.ActiveModel != "" {
		h.Model = res.ActiveModel
		h.ModelAlias = res.ActiveModelAlias
	}
	if res.ActiveProvider != "" {
		h.Provider = res.ActiveProvider
	}
	if res.ActiveThinkingLevel != "" {
		h.ThinkingLevel = res.ActiveThinkingLevel
	}
	if h.Model != tr.Header.Model || h.Provider != tr.Header.Provider || h.ModelAlias != tr.Header.ModelAlias {
		h.Connection, h.BaseURL, h.Protocol = "", "", ""
	}
	return h, msgs, ids, res.LeafID, nil
}

func wrapNotFound(err error) error {
	if errors.Is(err, pubsession.ErrSessionNotFound) {
		return fmt.Errorf("%w: %w", err, os.ErrNotExist)
	}
	return err
}

// List returns the headers of all sessions in the store, sorted by UpdatedAt descending.
func (s *Store) List() ([]SessionHeader, error) {
	sums, err := s.pub.List(pubsession.ListFilter{IncludeAll: true})
	if err != nil {
		return nil, err
	}
	headers := make([]SessionHeader, len(sums))
	for i, sum := range sums {
		headers[i] = SessionHeader{
			Version:       SchemaVersion,
			ID:            sum.ID,
			CreatedAt:     sum.CreatedAt,
			UpdatedAt:     sum.UpdatedAt,
			Title:         sum.Title,
			Model:         sum.Model,
			Provider:      sum.Provider,
			ThinkingLevel: sum.ThinkingLevel,
			ParentSession: sum.ParentSession,
			Cwd:           sum.Cwd,
		}
	}
	return headers, nil
}

// Append adds messages to an existing session file and updates timestamps.
func (s *Store) Append(id string, updatedAt time.Time, messages agentcore.MessageList) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tr, err := s.pub.Get(id)
	if err != nil {
		return wrapNotFound(err)
	}
	parentID := tr.LeafID
	pubEntries := make([]pubsession.Entry, 0, len(messages))
	for _, m := range messages {
		pe := messageToPubEntry(m, pubsession.NewEntryID(), parentID, updatedAt)
		pubEntries = append(pubEntries, pe)
		parentID = pe.ID
	}
	if len(pubEntries) > 0 {
		if _, err := s.pub.Append(id, pubEntries...); err != nil {
			return err
		}
	}
	if !updatedAt.IsZero() && updatedAt.After(tr.Header.UpdatedAt) {
		_ = s.pub.UpdateHeader(id, func(h *pubsession.Header) error {
			h.UpdatedAt = updatedAt
			return nil
		})
	}
	return nil
}

// refreshRoute keeps branch appends and compaction metadata in sync. Skip
// rewriting the transcript on ordinary turns when the route is unchanged.
func (s *Store) refreshRoute(header SessionHeader, old pubsession.Header, now time.Time, touch bool) error {
	hasModel := header.Model != "" || header.Provider != "" || header.ModelAlias != ""
	changed := (header.Model != "" && header.Model != old.Model) ||
		(header.Provider != "" && header.Provider != old.Provider) ||
		(header.ThinkingLevel != "" && header.ThinkingLevel != old.ThinkingLevel) ||
		(header.SystemPrompt != "" && header.SystemPrompt != old.SystemPrompt) ||
		(hasModel && (header.ModelAlias != old.ModelAlias || header.Connection != old.Connection || header.Protocol != old.Protocol || header.BaseURL != old.BaseURL))
	if !changed && !(touch && now.After(old.UpdatedAt)) {
		return nil
	}
	return s.pub.UpdateHeader(header.ID, func(h *pubsession.Header) error {
		if header.Model != "" {
			h.Model = header.Model
		}
		if header.Provider != "" {
			h.Provider = header.Provider
		}
		if header.ThinkingLevel != "" {
			h.ThinkingLevel = header.ThinkingLevel
		}
		if header.SystemPrompt != "" {
			h.SystemPrompt = header.SystemPrompt
		}
		if hasModel {
			h.Connection, h.Protocol, h.BaseURL = header.Connection, header.Protocol, header.BaseURL
			h.ModelAlias = header.ModelAlias
		}
		if now.After(h.UpdatedAt) {
			h.UpdatedAt = now
		}
		return nil
	})
}

// AppendBranch appends messages as a chain descending from parentLeafID,
// preserving every existing entry in the session file.
func (s *Store) AppendBranch(header SessionHeader, parentLeafID string, messages agentcore.MessageList) (string, error) {
	_, leaf, err := s.AppendBranchWithIDs(header, parentLeafID, messages)
	return leaf, err
}

// AppendBranchWithIDs appends messages as a chain descending from parentLeafID,
// preserving every existing entry in the session file, and returns the appended
// entry IDs in order alongside the new leaf ID.
func (s *Store) AppendBranchWithIDs(header SessionHeader, parentLeafID string, messages agentcore.MessageList) ([]string, string, error) {
	if header.ID == "" {
		return nil, "", fmt.Errorf("session: header ID must not be empty")
	}
	now := header.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	existingTr, err := s.pub.Get(header.ID)
	isNew := false
	if err != nil {
		if !errors.Is(err, pubsession.ErrSessionNotFound) {
			return nil, "", err
		}
		if _, cerr := s.pub.Create(toPubHeader(header)); cerr != nil {
			return nil, "", cerr
		}
		isNew = true
	}

	leaf := parentLeafID
	var ids []string
	if len(messages) > 0 {
		parent := parentLeafID
		pubEntries := make([]pubsession.Entry, 0, len(messages))
		for _, m := range messages {
			pe := messageToPubEntry(m, pubsession.NewEntryID(), parent, now)
			pubEntries = append(pubEntries, pe)
			parent = pe.ID
		}
		appended, err := s.pub.Append(header.ID, pubEntries...)
		if err != nil {
			return nil, "", err
		}
		ids = make([]string, len(appended))
		for i, ae := range appended {
			ids[i] = ae.ID
		}
		leaf = appended[len(appended)-1].ID
	}

	if !isNew {
		if err := s.refreshRoute(header, existingTr.Header, now, len(messages) == 0); err != nil {
			return nil, "", err
		}
	}
	return ids, leaf, nil
}

// AppendCompaction appends a non-destructive EntryTypeCompaction node descending
// from parentLeafID with firstKeptEntryID, returning the new compaction entry ID.
func (s *Store) AppendCompaction(header SessionHeader, parentLeafID, firstKeptEntryID, summary string, tokensBefore int, details json.RawMessage, now time.Time) (string, error) {
	if header.ID == "" {
		return "", fmt.Errorf("session: header ID must not be empty")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	existingTr, err := s.pub.Get(header.ID)
	isNew := false
	if err != nil {
		if !errors.Is(err, pubsession.ErrSessionNotFound) {
			return "", err
		}
		if _, cerr := s.pub.Create(toPubHeader(header)); cerr != nil {
			return "", cerr
		}
		isNew = true
	}

	pe := pubsession.Entry{
		ID:        pubsession.NewEntryID(),
		ParentID:  parentLeafID,
		Timestamp: now,
		Type:      pubsession.EntryTypeCompaction,
		Compaction: &pubsession.CompactionData{
			Summary:          summary,
			FirstKeptEntryID: firstKeptEntryID,
			TokensBefore:     tokensBefore,
			Details:          details,
		},
	}
	appended, err := s.pub.Append(header.ID, pe)
	if err != nil {
		return "", err
	}

	if !isNew {
		if err := s.refreshRoute(header, existingTr.Header, now, false); err != nil {
			return "", err
		}
	}
	return appended[0].ID, nil
}

// Fork creates a new independent session containing the root -> leafID path
// from sourceID, preserving entry IDs/ParentIDs and inheriting Cwd.
func (s *Store) Fork(sourceID, leafID string, now time.Time) (SessionHeader, []Entry, error) {
	src, err := s.pub.Get(sourceID)
	if err != nil {
		return SessionHeader{}, nil, wrapNotFound(err)
	}
	var copiedPub []pubsession.Entry
	activeModel := src.Header.Model
	activeModelAlias := src.Header.ModelAlias
	activeProvider := src.Header.Provider
	activeTools := src.Header.ActiveTools
	hasActiveTools := src.Header.HasActiveTools || activeTools != nil
	activeThinking := src.Header.ThinkingLevel
	if leafID != "" {
		res, err := pubsession.ResolveBranchEntries(src.Header, src.Entries, leafID)
		if err != nil {
			return SessionHeader{}, nil, err
		}
		copiedPub = res.Path
		activeTools, hasActiveTools = res.ActiveTools, res.HasActiveTools
		if res.ActiveModel != "" {
			activeModel = res.ActiveModel
			activeModelAlias = res.ActiveModelAlias
		}
		if res.ActiveProvider != "" {
			activeProvider = res.ActiveProvider
		}
		if res.ActiveThinkingLevel != "" {
			activeThinking = res.ActiveThinkingLevel
		}
	}

	newPubHeader := pubsession.Header{
		Version:        SchemaVersion,
		CreatedAt:      now,
		UpdatedAt:      now,
		Title:          src.Header.Title,
		Model:          activeModel,
		ModelAlias:     activeModelAlias,
		Provider:       activeProvider,
		ThinkingLevel:  activeThinking,
		SystemPrompt:   src.Header.SystemPrompt,
		ActiveTools:    slices.Clone(activeTools),
		HasActiveTools: hasActiveTools,
		ParentSession:  sourceID,
		Cwd:            src.Header.Cwd,
	}
	if activeModel == src.Header.Model && activeProvider == src.Header.Provider && activeModelAlias == src.Header.ModelAlias {
		newPubHeader.Connection, newPubHeader.BaseURL, newPubHeader.Protocol = src.Header.Connection, src.Header.BaseURL, src.Header.Protocol
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	created, err := s.pub.Create(newPubHeader)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	if len(copiedPub) > 0 {
		if err := s.pub.WriteTranscript(created, copiedPub); err != nil {
			_ = s.pub.Delete(created.ID)
			return SessionHeader{}, nil, err
		}
	}

	return fromPubHeader(created), filterAndReparentMessageEntries(copiedPub), nil
}

func toPubHeader(h SessionHeader) pubsession.Header {
	return pubsession.Header{
		Version:          h.Version,
		ID:               h.ID,
		CreatedAt:        h.CreatedAt,
		UpdatedAt:        h.UpdatedAt,
		Title:            h.Title,
		Cwd:              h.Cwd,
		Model:            h.Model,
		ModelAlias:       h.ModelAlias,
		Connection:       h.Connection,
		Protocol:         h.Protocol,
		BaseURL:          h.BaseURL,
		Provider:         h.Provider,
		ThinkingLevel:    h.ThinkingLevel,
		SystemPrompt:     h.SystemPrompt,
		ActiveTools:      slices.Clone(h.ActiveTools),
		HasActiveTools:   h.HasActiveTools || h.ActiveTools != nil,
		ParentSession:    h.ParentSession,
		ContextFrom:      h.ContextFrom,
		ContextWatermark: h.ContextWatermark,
	}
}

func fromPubHeader(h pubsession.Header) SessionHeader {
	return SessionHeader{
		Version:          h.Version,
		ID:               h.ID,
		CreatedAt:        h.CreatedAt,
		UpdatedAt:        h.UpdatedAt,
		Title:            h.Title,
		Model:            h.Model,
		ModelAlias:       h.ModelAlias,
		Connection:       h.Connection,
		Protocol:         h.Protocol,
		BaseURL:          h.BaseURL,
		Provider:         h.Provider,
		ThinkingLevel:    h.ThinkingLevel,
		SystemPrompt:     h.SystemPrompt,
		ActiveTools:      slices.Clone(h.ActiveTools),
		HasActiveTools:   h.HasActiveTools || h.ActiveTools != nil,
		ParentSession:    h.ParentSession,
		Cwd:              h.Cwd,
		ContextFrom:      h.ContextFrom,
		ContextWatermark: h.ContextWatermark,
	}
}

func toPubEntry(e Entry) pubsession.Entry {
	if e.pub != nil && (e.Message == nil || e.pub.Type == pubsession.EntryTypeBranchSummary) {
		pe := *e.pub
		pe.ID = e.ID
		pe.ParentID = e.ParentID
		pe.Timestamp = e.Timestamp
		return pe
	}
	pe := messageToPubEntry(e.Message, e.ID, e.ParentID, e.Timestamp)
	if pe.Type == pubsession.EntryTypeCompaction && pe.Compaction != nil && e.pub != nil && e.pub.Compaction != nil {
		pe.Compaction.FirstKeptEntryID = e.pub.Compaction.FirstKeptEntryID
	}
	return pe
}

// MessageToPubEntry converts an internal agentcore.Message into a public session.Entry.
func MessageToPubEntry(m agentcore.Message, id, parentID string, ts time.Time) pubsession.Entry {
	return messageToPubEntry(m, id, parentID, ts)
}

// PubEntryToMessage converts a public session.Entry into an agentcore.Message when
// the entry carries context-bearing message data (message, compaction, branch_summary).
func PubEntryToMessage(pe pubsession.Entry) (agentcore.Message, bool) {
	return pubEntryToMessage(pe)
}

// PubEntriesToMessages converts public context entries into aligned
// agentcore.MessageList and entry IDs.
func PubEntriesToMessages(entries []pubsession.Entry) (agentcore.MessageList, []string) {
	msgs := make(agentcore.MessageList, 0, len(entries))
	ids := make([]string, 0, len(entries))
	for _, pe := range entries {
		if m, ok := pubEntryToMessage(pe); ok {
			msgs = append(msgs, m)
			ids = append(ids, pe.ID)
		}
	}
	return msgs, ids
}

// BranchSummaryMessage wraps a branch summary in the prompt-ready UserMessage
// format used when switching or resuming branches.
func BranchSummaryMessage(summary string, ts int64) agentcore.UserMessage {
	return agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content: agentcore.ContentList{
			agentcore.NewTextContent("[Branch summary from previous exploration]\n\n<summary>\n" + summary + "\n</summary>"),
		},
		Timestamp: ts,
	}
}

func messageToPubEntry(m agentcore.Message, id, parentID string, ts time.Time) pubsession.Entry {
	if cm, ok := m.(agentcore.CompactionMessage); ok {
		return pubsession.Entry{
			ID:        id,
			ParentID:  parentID,
			Timestamp: ts,
			Type:      pubsession.EntryTypeCompaction,
			Compaction: &pubsession.CompactionData{
				Summary:      cm.Summary,
				TokensBefore: cm.TokensBefore,
				Details:      cm.Details,
			},
		}
	}
	return pubsession.Entry{
		ID:        id,
		ParentID:  parentID,
		Timestamp: ts,
		Type:      pubsession.EntryTypeMessage,
		Message:   toPubMessage(m),
	}
}

func fromPubEntry(pe pubsession.Entry) Entry {
	cp := pe
	e := Entry{
		ID:        pe.ID,
		ParentID:  pe.ParentID,
		Timestamp: pe.Timestamp,
		Type:      pe.Type,
		pub:       &cp,
	}
	if m, ok := pubEntryToMessage(pe); ok {
		e.Message = m
	}
	return e
}

func pubEntryToMessage(pe pubsession.Entry) (agentcore.Message, bool) {
	switch pe.Type {
	case pubsession.EntryTypeCompaction:
		if pe.Compaction == nil {
			return nil, false
		}
		return agentcore.CompactionMessage{
			RoleField:    agentcore.RoleCompaction,
			Summary:      pe.Compaction.Summary,
			TokensBefore: pe.Compaction.TokensBefore,
			Details:      pe.Compaction.Details,
			Timestamp:    pe.Timestamp.UnixMilli(),
		}, true
	case pubsession.EntryTypeMessage:
		if pe.Message == nil {
			return nil, false
		}
		return fromPubMessage(pe.Message), true
	case pubsession.EntryTypeBranchSummary:
		if pe.BranchSummary == nil {
			return nil, false
		}
		return BranchSummaryMessage(pe.BranchSummary.Summary, pe.Timestamp.UnixMilli()), true
	default:
		return nil, false
	}
}

func toPubMessage(m agentcore.Message) *pubsession.Message {
	if m == nil {
		return nil
	}
	switch msg := m.(type) {
	case agentcore.UserMessage:
		return &pubsession.Message{
			Role:      pubsession.RoleUser,
			Content:   toPubContent(msg.Content),
			Timestamp: msg.Timestamp,
		}
	case agentcore.AssistantMessage:
		var usage *pubsession.MessageUsage
		if msg.Usage != nil {
			usage = &pubsession.MessageUsage{
				InputTokens:      msg.Usage.InputTokens,
				OutputTokens:     msg.Usage.OutputTokens,
				CacheReadTokens:  msg.Usage.CacheReadTokens,
				CacheWriteTokens: msg.Usage.CacheWriteTokens,
				EstimatedCostUSD: msg.Usage.EstimatedCostUSD,
			}
		}
		return &pubsession.Message{
			Role:          pubsession.RoleAssistant,
			Content:       toPubContent(msg.Content),
			API:           msg.API,
			Provider:      msg.Provider,
			Model:         msg.Model,
			Usage:         usage,
			StopReason:    msg.StopReason,
			ErrorMessage:  msg.ErrorMessage,
			ResponseModel: msg.ResponseModel,
			ResponseID:    msg.ResponseID,
			Timestamp:     msg.Timestamp,
		}
	case agentcore.ToolResultMessage:
		var details json.RawMessage
		if msg.Details != nil {
			if raw, ok := msg.Details.(json.RawMessage); ok {
				details = raw
			} else if b, err := json.Marshal(msg.Details); err == nil {
				details = b
			}
		}
		return &pubsession.Message{
			Role:       pubsession.RoleToolResult,
			Content:    toPubContent(msg.Content),
			ToolCallID: msg.ToolCallID,
			ToolName:   msg.ToolName,
			Details:    details,
			IsError:    msg.IsError,
			Timestamp:  msg.Timestamp,
		}
	default:
		return nil
	}
}

func fromPubMessage(pm *pubsession.Message) agentcore.Message {
	if pm == nil {
		return nil
	}
	content := fromPubContent(pm.Content)
	switch pm.Role {
	case pubsession.RoleUser:
		return agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   content,
			Timestamp: pm.Timestamp,
		}
	case pubsession.RoleAssistant:
		var usage *agentcore.Usage
		if pm.Usage != nil {
			usage = &agentcore.Usage{
				InputTokens:      pm.Usage.InputTokens,
				OutputTokens:     pm.Usage.OutputTokens,
				CacheReadTokens:  pm.Usage.CacheReadTokens,
				CacheWriteTokens: pm.Usage.CacheWriteTokens,
				EstimatedCostUSD: pm.Usage.EstimatedCostUSD,
			}
		}
		return agentcore.AssistantMessage{
			RoleField:     agentcore.RoleAssistant,
			Content:       content,
			API:           pm.API,
			Provider:      pm.Provider,
			Model:         pm.Model,
			Usage:         usage,
			StopReason:    pm.StopReason,
			ErrorMessage:  pm.ErrorMessage,
			ResponseModel: pm.ResponseModel,
			ResponseID:    pm.ResponseID,
			Timestamp:     pm.Timestamp,
		}
	case pubsession.RoleToolResult:
		var details any
		if len(pm.Details) > 0 {
			var decoded any
			if err := json.Unmarshal(pm.Details, &decoded); err == nil {
				details = decoded
			}
		}
		return agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: pm.ToolCallID,
			ToolName:   pm.ToolName,
			Content:    content,
			Details:    details,
			IsError:    pm.IsError,
			Timestamp:  pm.Timestamp,
		}
	default:
		return nil
	}
}

func toPubContent(cl agentcore.ContentList) []pubsession.ContentBlock {
	if cl == nil {
		return nil
	}
	out := make([]pubsession.ContentBlock, 0, len(cl))
	for _, c := range cl {
		switch b := c.(type) {
		case agentcore.TextContent:
			out = append(out, pubsession.ContentBlock{
				Type:          pubsession.ContentTypeText,
				Text:          b.Text,
				TextSignature: b.TextSignature,
			})
		case agentcore.ThinkingContent:
			out = append(out, pubsession.ContentBlock{
				Type:              pubsession.ContentTypeThinking,
				Thinking:          b.Thinking,
				ThinkingSignature: b.ThinkingSignature,
				Redacted:          b.Redacted,
			})
		case agentcore.ToolCallContent:
			out = append(out, pubsession.ContentBlock{
				Type:             pubsession.ContentTypeToolCall,
				ID:               b.ID,
				Name:             b.Name,
				Arguments:        b.Arguments,
				ThoughtSignature: b.ThoughtSignature,
			})
		case agentcore.ImageContent:
			out = append(out, pubsession.ContentBlock{
				Type:     pubsession.ContentTypeImage,
				Data:     b.Data,
				MimeType: b.MimeType,
			})
		}
	}
	return out
}

func fromPubContent(blocks []pubsession.ContentBlock) agentcore.ContentList {
	if blocks == nil {
		return nil
	}
	out := make(agentcore.ContentList, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case pubsession.ContentTypeText:
			out = append(out, agentcore.TextContent{
				Type:          agentcore.ContentTypeText,
				Text:          b.Text,
				TextSignature: b.TextSignature,
			})
		case pubsession.ContentTypeThinking:
			out = append(out, agentcore.ThinkingContent{
				Type:              agentcore.ContentTypeThinking,
				Thinking:          b.Thinking,
				ThinkingSignature: b.ThinkingSignature,
				Redacted:          b.Redacted,
			})
		case pubsession.ContentTypeToolCall:
			out = append(out, agentcore.ToolCallContent{
				Type:             agentcore.ContentTypeToolCall,
				ID:               b.ID,
				Name:             b.Name,
				Arguments:        b.Arguments,
				ThoughtSignature: b.ThoughtSignature,
			})
		case pubsession.ContentTypeImage:
			out = append(out, agentcore.ImageContent{
				Type:     agentcore.ContentTypeImage,
				Data:     b.Data,
				MimeType: b.MimeType,
			})
		}
	}
	return out
}
