package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const sessionLockStripes = 64

// FileStore persists sessions as <id>.jsonl files under a root directory.
// It is safe for concurrent use within a single process.
type FileStore struct {
	dir string

	allocMu       sync.Mutex
	lastAutoMicro int64

	locks [sessionLockStripes]sync.Mutex

	cacheMu sync.RWMutex
	cache   map[string]cachedSummary
}

type cachedSummary struct {
	modTime       time.Time
	size          int64
	normalizedCwd string
	header        Header
	summary       Summary
	hasHeader     bool
}

// NewFileStore constructs a FileStore rooted at dir, creating dir if needed.
func NewFileStore(dir string) (*FileStore, error) {
	if dir == "" {
		return nil, fmt.Errorf("session: store dir must not be empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("session: create store dir: %w", err)
	}
	return &FileStore{
		dir:   dir,
		cache: make(map[string]cachedSummary),
	}, nil
}

// Dir returns the store's root directory.
func (s *FileStore) Dir() string { return s.dir }

func (s *FileStore) path(id string) string {
	return filepath.Join(s.dir, FileName(id))
}

func (s *FileStore) sessionLock(id string) *sync.Mutex {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	h := uint32(offset32)
	for i := 0; i < len(id); i++ {
		h ^= uint32(id[i])
		h *= prime32
	}
	return &s.locks[h%sessionLockStripes]
}

// Create initializes a new session file with the given Header. If header.ID is
// empty, a unique time-ordered ID is generated. If a session with the same ID
// already exists, ErrSessionExists is returned.
func (s *FileStore) Create(header Header) (Header, error) {
	now := time.Now().UTC()
	autoID := header.ID == ""
	if !autoID {
		if err := validateSessionID(header.ID); err != nil {
			return Header{}, err
		}
	}
	if header.CreatedAt.IsZero() {
		header.CreatedAt = now
	}
	if header.UpdatedAt.IsZero() {
		header.UpdatedAt = header.CreatedAt
	}
	header.Version = SchemaVersion

	baseID := ""
	for attempt := 0; attempt < 32; attempt++ {
		if autoID {
			if attempt == 0 {
				baseID = s.allocateUniqueID(now)
				header.ID = baseID
			} else if attempt < 8 {
				header.ID = s.allocateUniqueID(now.Add(time.Duration(attempt) * time.Microsecond))
			} else {
				header.ID = baseID + "-" + NewEntryID()
			}
		}
		created, err := s.createOnce(header)
		if err == nil {
			return created, nil
		}
		if autoID && errors.Is(err, ErrSessionExists) {
			continue
		}
		return Header{}, err
	}
	return Header{}, fmt.Errorf("session: failed to allocate unique session id")
}

func (s *FileStore) createOnce(header Header) (Header, error) {
	mu := s.sessionLock(header.ID)
	mu.Lock()
	defer mu.Unlock()

	target := s.path(header.ID)
	claim, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return Header{}, fmt.Errorf("%w: %s", ErrSessionExists, header.ID)
		}
		return Header{}, fmt.Errorf("session: claim %s: %w", header.ID, err)
	}
	if err := claim.Close(); err != nil {
		_ = os.Remove(target)
		return Header{}, fmt.Errorf("session: close claim %s: %w", header.ID, err)
	}

	if err := s.writeAtomicEntries(header.ID, header, nil); err != nil {
		_ = os.Remove(target)
		return Header{}, err
	}
	s.refreshCacheFromStat(header.ID, header, nil)
	return cloneHeader(header), nil
}

func (s *FileStore) allocateUniqueID(now time.Time) string {
	s.allocMu.Lock()
	defer s.allocMu.Unlock()

	micro := now.UnixMicro()
	if micro <= s.lastAutoMicro {
		micro = s.lastAutoMicro + 1
	}
	for i := 0; i < 1000; i++ {
		cand := NewID(time.UnixMicro(micro).UTC())
		if _, err := os.Stat(s.path(cand)); errors.Is(err, os.ErrNotExist) {
			s.lastAutoMicro = micro
			return cand
		}
		micro++
	}
	s.lastAutoMicro = micro
	return NewID(time.UnixMicro(micro).UTC()) + "-" + NewEntryID()
}

// Append appends entries to an existing session using O_APPEND without rewriting
// the file. Missing entry IDs and timestamps are generated automatically.
// Callers must set entries[0].ParentID when continuing an existing branch; an
// empty entries[0].ParentID intentionally starts a root branch (used by Reset),
// while consecutive entries in the same batch with empty ParentID chain onto
// the previous entry in the batch.
//
// If the existing file uses an older schema version (< SchemaVersion), Append
// atomically migrates the file to SchemaVersion before including the new entries.
func (s *FileStore) Append(id string, entries ...Entry) ([]Entry, error) {
	if err := validateSessionID(id); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		mu := s.sessionLock(id)
		mu.Lock()
		_, err := os.Stat(s.path(id))
		mu.Unlock()
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, id)
		}
		if err != nil {
			return nil, fmt.Errorf("session: stat %s: %w", id, err)
		}
		return nil, nil
	}

	prepared, buf, err := prepareAppendBatch(entries)
	if err != nil {
		return nil, err
	}

	mu := s.sessionLock(id)
	mu.Lock()
	defer mu.Unlock()

	target := s.path(id)
	if ver, ok := s.cachedHeaderVersion(id); !ok || ver != SchemaVersion {
		ver, err := readFileHeaderVersion(target)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, id)
			}
			return nil, err
		}
		if ver <= 0 || ver > SchemaVersion {
			return nil, fmt.Errorf("%w: %d (supported 1..%d)", ErrUnsupportedVersion, ver, SchemaVersion)
		}
		if ver < SchemaVersion {
			return s.rewriteAppendLocked(id, prepared)
		}
	}

	f, err := os.OpenFile(target, os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, id)
		}
		return nil, fmt.Errorf("session: open append %s: %w", id, err)
	}
	// Normal append probes just the final byte. If the prior write was
	// interrupted, decode and atomically republish the recovered transcript
	// with the batch. A valid last entry without a newline is preserved.
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	var end [1]byte
	if _, err := f.ReadAt(end[:], info.Size()-1); err != nil {
		f.Close()
		return nil, fmt.Errorf("session: read tail: %w", err)
	}
	if end[0] != '\n' {
		if err := f.Close(); err != nil {
			return nil, err
		}
		return s.rewriteAppendLocked(id, prepared)
	}
	n, writeErr := f.Write(buf.Bytes())
	closeErr := f.Close()
	if writeErr != nil {
		return nil, fmt.Errorf("session: append %s: %w", id, writeErr)
	}
	if n != buf.Len() {
		return nil, fmt.Errorf("session: append %s: short write (%d/%d)", id, n, buf.Len())
	}
	if closeErr != nil {
		return nil, fmt.Errorf("session: close append %s: %w", id, closeErr)
	}

	s.updateCacheAfterAppend(id, prepared)
	return cloneEntries(prepared), nil
}

// Legacy migration and recovery both need a complete, atomic rewrite.
func (s *FileStore) rewriteAppendLocked(id string, prepared []Entry) ([]Entry, error) {
	tr, err := s.getLocked(id)
	if err != nil {
		return nil, err
	}
	tr.Header.Version = SchemaVersion
	combined := append(tr.Entries, prepared...)
	if err := s.writeAtomicEntries(id, tr.Header, combined); err != nil {
		return nil, err
	}
	s.refreshCacheFromStat(id, tr.Header, combined)
	return cloneEntries(prepared), nil
}

func (s *FileStore) cachedHeaderVersion(id string) (int, bool) {
	s.cacheMu.RLock()
	cached, ok := s.cache[id]
	s.cacheMu.RUnlock()
	if !ok || !cached.hasHeader {
		return 0, false
	}
	return cached.header.Version, true
}

func readFileHeaderVersion(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("session: open %s: %w", filepath.Base(path), err)
	}
	defer f.Close()

	raw, _, err := readLine(bufio.NewReaderSize(f, scanBufInit))
	if err != nil {
		return 0, fmt.Errorf("session: read header: %w", err)
	}
	var probe struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return 0, fmt.Errorf("session: parse header: %w", err)
	}
	return probe.Version, nil
}

func prepareAppendBatch(entries []Entry) ([]Entry, bytes.Buffer, error) {
	now := time.Now().UTC()
	prepared := cloneEntries(entries)
	var buf bytes.Buffer

	for i := range prepared {
		if prepared[i].ID == "" {
			prepared[i].ID = NewEntryID()
		}
		if prepared[i].Timestamp.IsZero() {
			prepared[i].Timestamp = now
		}
		if i > 0 && prepared[i].ParentID == "" {
			prepared[i].ParentID = prepared[i-1].ID
		}
		if err := validateEntry(prepared[i]); err != nil {
			return nil, bytes.Buffer{}, fmt.Errorf("session: entry[%d]: %w", i, err)
		}
		if err := encodeLine(&buf, prepared[i]); err != nil {
			return nil, bytes.Buffer{}, fmt.Errorf("session: encode entry[%d]: %w", i, err)
		}
	}
	return prepared, buf, nil
}

// List returns session summaries sorted by UpdatedAt descending. It uses an
// mtime+size cache to skip parsing unchanged session files.
func (s *FileStore) List(filter ListFilter) ([]Summary, error) {
	dirEntries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("session: read store dir: %w", err)
	}

	seen := make(map[string]struct{}, len(dirEntries))
	var out []Summary
	filterCwd := ""
	if filter.Cwd != "" && !filter.IncludeAll {
		filterCwd = normalizeCwd(filter.Cwd)
	}

	for _, de := range dirEntries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".jsonl") {
			continue
		}
		id := strings.TrimSuffix(de.Name(), ".jsonl")
		if err := validateSessionID(id); err != nil {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		seen[id] = struct{}{}

		sum, normCwd, ok := s.loadCachedSummary(id, info.ModTime(), info.Size())
		if !ok {
			continue
		}
		if filterCwd != "" && normCwd != filterCwd {
			continue
		}
		out = append(out, sum)
	}

	s.pruneCache(seen)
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

func (s *FileStore) loadCachedSummary(id string, modTime time.Time, size int64) (Summary, string, bool) {
	s.cacheMu.RLock()
	cached, ok := s.cache[id]
	s.cacheMu.RUnlock()
	if ok && cached.modTime.Equal(modTime) && cached.size == size {
		return cached.summary, cached.normalizedCwd, true
	}

	mu := s.sessionLock(id)
	mu.Lock()
	defer mu.Unlock()

	f, err := os.Open(s.path(id))
	if err != nil {
		return Summary{}, "", false
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return Summary{}, "", false
	}
	header, entries, err := ReadJSONL(f)
	if err != nil {
		return Summary{}, "", false
	}
	sum := deriveSummary(header, entries, info.ModTime())
	normCwd := normalizeCwd(sum.Cwd)

	s.cacheMu.Lock()
	s.cache[id] = cachedSummary{
		modTime:       info.ModTime(),
		size:          info.Size(),
		normalizedCwd: normCwd,
		header:        header,
		summary:       sum,
		hasHeader:     true,
	}
	s.cacheMu.Unlock()
	return sum, normCwd, true
}

func (s *FileStore) pruneCache(seen map[string]struct{}) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	for id := range s.cache {
		if _, ok := seen[id]; !ok {
			delete(s.cache, id)
		}
	}
}

func (s *FileStore) refreshCacheFromStat(id string, header Header, entries []Entry) {
	info, err := os.Stat(s.path(id))
	if err != nil {
		s.evictCache(id)
		return
	}
	sum := deriveSummary(header, entries, info.ModTime())
	s.cacheMu.Lock()
	s.cache[id] = cachedSummary{
		modTime:       info.ModTime(),
		size:          info.Size(),
		normalizedCwd: normalizeCwd(sum.Cwd),
		header:        cloneHeader(header),
		summary:       sum,
		hasHeader:     true,
	}
	s.cacheMu.Unlock()
}

func (s *FileStore) updateCacheAfterAppend(id string, appended []Entry) {
	info, err := os.Stat(s.path(id))
	if err != nil {
		s.evictCache(id)
		return
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()

	cached, ok := s.cache[id]
	if !ok || !cached.hasHeader {
		return
	}
	expectedParent := cached.summary.LeafID
	for _, e := range appended {
		if e.ParentID != expectedParent {
			delete(s.cache, id)
			return
		}
		expectedParent = e.ID
	}
	sum := cached.summary
	sum.EntryCount += len(appended)
	for _, e := range appended {
		if e.Type == EntryTypeMessage && e.Message != nil {
			sum.MessageCount++
			if sum.Title == cached.header.ID && cached.header.Title == "" && e.Message.Role == RoleUser {
				if txt := strings.TrimSpace(e.Message.Text()); txt != "" {
					sum.Title = truncateTitle(txt, 80)
				}
			}
		}
		if e.Type == EntryTypeModelChange && e.ModelChange != nil {
			sum.Model = e.ModelChange.Model
			if e.ModelChange.Provider != "" {
				sum.Provider = e.ModelChange.Provider
			}
		}
		if e.Type == EntryTypeThinkingLevelChange && e.ThinkingLevelChange != nil && e.ThinkingLevelChange.Level != "" {
			sum.ThinkingLevel = e.ThinkingLevelChange.Level
		}
		if e.Timestamp.After(sum.UpdatedAt) {
			sum.UpdatedAt = e.Timestamp
		}
	}
	if len(appended) > 0 {
		sum.LeafID = appended[len(appended)-1].ID
	}
	cached.modTime = info.ModTime()
	cached.size = info.Size()
	cached.summary = sum
	s.cache[id] = cached
}

func (s *FileStore) evictCache(id string) {
	s.cacheMu.Lock()
	delete(s.cache, id)
	s.cacheMu.Unlock()
}

// Get loads the complete Header and Entry list for session id.
func (s *FileStore) Get(id string) (*Transcript, error) {
	if err := validateSessionID(id); err != nil {
		return nil, err
	}
	mu := s.sessionLock(id)
	mu.Lock()
	defer mu.Unlock()

	return s.getLocked(id)
}

func (s *FileStore) getLocked(id string) (*Transcript, error) {
	f, err := os.Open(s.path(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, id)
		}
		return nil, fmt.Errorf("session: open %s: %w", id, err)
	}
	defer f.Close()

	header, entries, err := ReadJSONL(f)
	if err != nil {
		return nil, err
	}
	leafID := activeLeaf(header, entries)
	return &Transcript{
		Header:  header,
		Entries: entries,
		LeafID:  leafID,
	}, nil
}

// Delete removes session id from disk and evicts its cached summary.
func (s *FileStore) Delete(id string) error {
	if err := validateSessionID(id); err != nil {
		return err
	}
	mu := s.sessionLock(id)
	mu.Lock()
	defer mu.Unlock()

	err := os.Remove(s.path(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrSessionNotFound, id)
		}
		return fmt.Errorf("session: delete %s: %w", id, err)
	}
	s.evictCache(id)
	return nil
}

// UpdateHeader atomically updates the Header line of session id while preserving
// its ID, SchemaVersion, and all existing entries.
func (s *FileStore) UpdateHeader(id string, mutate func(*Header) error) error {
	if err := validateSessionID(id); err != nil {
		return err
	}
	if mutate == nil {
		return fmt.Errorf("session: mutate func must not be nil")
	}
	return s.updateHeader(id, func(h *Header, _ []Entry) error { return mutate(h) })
}

// SelectLeaf records a branch switch without appending a synthetic message.
// An empty id selects the root, even for a non-empty transcript.
func (s *FileStore) SelectLeaf(id, leaf string) error {
	if err := validateSessionID(id); err != nil {
		return err
	}
	return s.updateHeader(id, func(h *Header, entries []Entry) error {
		if leaf != "" {
			if _, err := ResolveBranchEntries(*h, entries, leaf); err != nil {
				return err
			}
		}
		h.ActiveLeaf = leaf
		h.SelectedAt = ""
		if len(entries) > 0 {
			h.SelectedAt = entries[len(entries)-1].ID
		}
		h.UpdatedAt = time.Now().UTC()
		return nil
	})
}

func (s *FileStore) updateHeader(id string, mutate func(*Header, []Entry) error) error {
	mu := s.sessionLock(id)
	mu.Lock()
	defer mu.Unlock()
	tr, err := s.getLocked(id)
	if err != nil {
		return err
	}
	header := tr.Header
	if err := mutate(&header, tr.Entries); err != nil {
		return err
	}
	header.ID = id
	header.Version = SchemaVersion
	if err := s.writeAtomicEntries(id, header, tr.Entries); err != nil {
		return err
	}
	s.refreshCacheFromStat(id, header, tr.Entries)
	return nil
}

// UpdateTitle updates the title of session id.
func (s *FileStore) UpdateTitle(id, title string) error {
	return UpdateTitle(s, id, title)
}

// WriteTranscript atomically creates or replaces session id with header and
// entries in a single temp-file + rename commit, preserving explicit entry IDs
// and ParentIDs.
func (s *FileStore) WriteTranscript(header Header, entries []Entry) error {
	if err := validateSessionID(header.ID); err != nil {
		return err
	}
	now := time.Now().UTC()
	if header.CreatedAt.IsZero() {
		header.CreatedAt = now
	}
	if header.UpdatedAt.IsZero() {
		header.UpdatedAt = header.CreatedAt
	}
	header.Version = SchemaVersion

	prepared := cloneEntries(entries)
	for i := range prepared {
		if prepared[i].ID == "" {
			prepared[i].ID = NewEntryID()
		}
		if prepared[i].Timestamp.IsZero() {
			prepared[i].Timestamp = header.UpdatedAt
		}
		if err := validateEntry(prepared[i]); err != nil {
			return fmt.Errorf("session: entry[%d]: %w", i, err)
		}
	}

	mu := s.sessionLock(header.ID)
	mu.Lock()
	defer mu.Unlock()

	if err := s.writeAtomicEntries(header.ID, header, prepared); err != nil {
		return err
	}
	s.refreshCacheFromStat(header.ID, header, prepared)
	return nil
}

// Fork creates a new independent session containing the root -> fromEntryID path
// from sessionID with entries preserved verbatim. An empty fromEntryID produces
// an empty session linked via ParentSession.
func (s *FileStore) Fork(sessionID, fromEntryID string, opts ForkOptions) (*Summary, error) {
	src, err := s.Get(sessionID)
	if err != nil {
		return nil, err
	}

	var copied []Entry
	activeModel := src.Header.Model
	activeModelAlias := src.Header.ModelAlias
	activeProvider := src.Header.Provider
	activeTools := src.Header.ActiveTools
	hasActiveTools := src.Header.HasActiveTools || activeTools != nil
	activeThinking := src.Header.ThinkingLevel
	if fromEntryID != "" {
		res, err := ResolveBranchEntries(src.Header, src.Entries, fromEntryID)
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
	cwd := opts.Cwd
	if cwd == "" {
		cwd = src.Header.Cwd
	}
	title := opts.Title
	if title == "" {
		title = src.Header.Title
	}
	baseID := ""
	for attempt := 0; attempt < 32; attempt++ {
		var newID string
		if attempt == 0 {
			baseID = s.allocateUniqueID(now)
			newID = baseID
		} else if attempt < 8 {
			newID = s.allocateUniqueID(now.Add(time.Duration(attempt) * time.Microsecond))
		} else {
			newID = baseID + "-" + NewEntryID()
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
			SystemPrompt:   src.Header.SystemPrompt,
			ActiveTools:    slices.Clone(activeTools),
			HasActiveTools: hasActiveTools,
			ParentSession:  sessionID,
		}
		if activeModel == src.Header.Model && activeProvider == src.Header.Provider && activeModelAlias == src.Header.ModelAlias {
			newHeader.Connection, newHeader.BaseURL, newHeader.Protocol = src.Header.Connection, src.Header.BaseURL, src.Header.Protocol
		}

		mu := s.sessionLock(newID)
		mu.Lock()
		target := s.path(newID)
		claim, claimErr := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if claimErr != nil {
			mu.Unlock()
			if errors.Is(claimErr, os.ErrExist) {
				continue
			}
			return nil, fmt.Errorf("session: claim %s: %w", newID, claimErr)
		}
		if err := claim.Close(); err != nil {
			_ = os.Remove(target)
			mu.Unlock()
			return nil, fmt.Errorf("session: close claim %s: %w", newID, err)
		}
		writeErr := s.writeAtomicEntries(newID, newHeader, copied)
		if writeErr == nil {
			s.refreshCacheFromStat(newID, newHeader, copied)
		} else {
			_ = os.Remove(target)
		}
		mu.Unlock()
		if writeErr != nil {
			return nil, writeErr
		}

		info, _ := os.Stat(target)
		var modTime time.Time
		if info != nil {
			modTime = info.ModTime()
		}
		sum := deriveSummary(newHeader, copied, modTime)
		return &sum, nil
	}
	return nil, fmt.Errorf("session: failed to allocate unique fork session id")
}

// ResolveBranch loads sessionID and resolves the branch ending at leafEntryID.
func (s *FileStore) ResolveBranch(sessionID, leafEntryID string) (*BranchResolution, error) {
	tr, err := s.Get(sessionID)
	if err != nil {
		return nil, err
	}
	return ResolveBranchEntries(tr.Header, tr.Entries, leafEntryID)
}

// Export renders session id into w using the requested ExportOptions.
func (s *FileStore) Export(id string, w io.Writer, opts ExportOptions) error {
	if err := validateExportOptions(opts); err != nil {
		return err
	}
	tr, err := s.Get(id)
	if err != nil {
		return err
	}
	return exportTranscript(tr, w, opts)
}

func (s *FileStore) writeAtomicEntries(id string, header Header, entries []Entry) error {
	f, err := os.CreateTemp(s.dir, id+".*.tmp")
	if err != nil {
		return fmt.Errorf("session: create temp for %s: %w", id, err)
	}
	tmpPath := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return fmt.Errorf("session: chmod temp for %s: %w", id, err)
	}
	var buf bytes.Buffer
	if err := WriteJSONL(&buf, header, entries); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		_ = f.Close()
		return fmt.Errorf("session: write temp for %s: %w", id, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("session: close temp for %s: %w", id, err)
	}
	if err := os.Rename(tmpPath, s.path(id)); err != nil {
		return fmt.Errorf("session: commit %s: %w", id, err)
	}
	cleanup = false
	return nil
}
