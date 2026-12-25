package session

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	scanBufInit = 64 * 1024
)

// NewID returns a time-ordered session identifier in UTC (YYYYMMDD-HHMMSS-mmmmmm).
func NewID(now time.Time) string {
	u := now.UTC()
	return fmt.Sprintf("%s-%06d", u.Format("20060102-150405"), u.Nanosecond()/1000%1_000_000)
}

// NewEntryID returns an 8-character lowercase hex entry identifier.
func NewEntryID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(b[:])
}

// FileName returns the on-disk JSONL file name for a session ID.
func FileName(id string) string {
	return id + ".jsonl"
}

func validateSessionID(id string) error {
	if id == "" || id == "." || id == ".." {
		return fmt.Errorf("%w: %q", ErrInvalidSessionID, id)
	}
	if strings.ContainsAny(id, "/\\\x00") {
		return fmt.Errorf("%w: %q", ErrInvalidSessionID, id)
	}
	if filepath.Base(id) != id {
		return fmt.Errorf("%w: %q", ErrInvalidSessionID, id)
	}
	return nil
}

// WriteJSONL writes header (with Version forced to SchemaVersion) followed by
// entries in Schema v4 JSONL format.
func WriteJSONL(w io.Writer, header Header, entries []Entry) error {
	header.Version = SchemaVersion

	if err := encodeLine(w, header); err != nil {
		return fmt.Errorf("session: encode header: %w", err)
	}
	for i, e := range entries {
		if err := validateEntry(e); err != nil {
			return fmt.Errorf("session: entry[%d]: %w", i, err)
		}
		if err := encodeLine(w, e); err != nil {
			return fmt.Errorf("session: encode entry[%d]: %w", i, err)
		}
	}
	return nil
}

// ReadJSONL decodes a Schema v1, v2, v3, or v4 session JSONL stream into a
// Header and typed Entry slice.
func ReadJSONL(r io.Reader) (Header, []Entry, error) {
	reader := bufio.NewReaderSize(r, scanBufInit)
	raw, _, err := readLine(reader)
	if err == io.EOF {
		return Header{}, nil, fmt.Errorf("session: empty file (no header)")
	}
	if err != nil {
		return Header{}, nil, fmt.Errorf("session: read header: %w", err)
	}
	var header Header
	if err := json.Unmarshal(raw, &header); err != nil {
		return Header{}, nil, fmt.Errorf("session: parse header: %w", err)
	}
	if header.Version <= 0 || header.Version > SchemaVersion {
		return Header{}, nil, fmt.Errorf("%w: %d (supported 1..%d)", ErrUnsupportedVersion, header.Version, SchemaVersion)
	}

	var entries []Entry
	prevID := ""
	for line := 2; ; line++ {
		raw, terminated, readErr := readLine(reader)
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return Header{}, nil, fmt.Errorf("session: read line %d: %w", line, readErr)
		}
		if !terminated && tornObject(raw) {
			break
		}
		if len(strings.TrimSpace(string(raw))) == 0 {
			continue
		}
		var e Entry
		var err error
		switch {
		case header.Version < 3:
			e, err = decodeLegacyBareLine(raw, deterministicLegacyEntryID(header.ID, line), prevID, header.UpdatedAt)
		case header.Version == 3:
			e, err = decodeV3Line(raw)
		default:
			e, err = decodeV4Line(raw)
		}
		if err != nil {
			return Header{}, nil, fmt.Errorf("session: parse line %d: %w", line, err)
		}
		entries = append(entries, e)
		prevID = e.ID
	}
	return header, entries, nil
}

type legacyCompactionMsg struct {
	Role         string          `json:"role"`
	Summary      string          `json:"summary"`
	TokensBefore int             `json:"tokensBefore,omitempty"`
	Details      json.RawMessage `json:"details,omitempty"`
	Timestamp    int64           `json:"timestamp"`
}

func decodeLegacyMessagePayload(raw json.RawMessage) (EntryType, *Message, *CompactionData, error) {
	var probe struct {
		Role string `json:"role"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return "", nil, nil, fmt.Errorf("peek message role: %w", err)
	}
	if probe.Role == "" {
		return "", nil, nil, fmt.Errorf("entry message missing role")
	}
	if probe.Role == "compaction" {
		var cm legacyCompactionMsg
		if err := json.Unmarshal(raw, &cm); err != nil {
			return "", nil, nil, fmt.Errorf("decode compaction message: %w", err)
		}
		return EntryTypeCompaction, nil, &CompactionData{
			Summary:      cm.Summary,
			TokensBefore: cm.TokensBefore,
			Details:      cm.Details,
		}, nil
	}
	var m Message
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", nil, nil, fmt.Errorf("decode message: %w", err)
	}
	switch m.Role {
	case RoleUser, RoleAssistant, RoleToolResult:
	default:
		return "", nil, nil, fmt.Errorf("unknown message role %q", m.Role)
	}
	return EntryTypeMessage, &m, nil, nil
}

func deterministicLegacyEntryID(sessionID string, lineNum int) string {
	sum := sha256.Sum256([]byte(sessionID + ":" + strconv.Itoa(lineNum)))
	return hex.EncodeToString(sum[:4])
}

func decodeLegacyBareLine(raw []byte, id, parentID string, fallbackTS time.Time) (Entry, error) {
	et, msg, comp, err := decodeLegacyMessagePayload(raw)
	if err != nil {
		return Entry{}, err
	}
	return Entry{
		ID:         id,
		ParentID:   parentID,
		Timestamp:  fallbackTS,
		Type:       et,
		Message:    msg,
		Compaction: comp,
	}, nil
}

func decodeV3Line(raw []byte) (Entry, error) {
	var probe struct {
		ID        string          `json:"id"`
		ParentID  string          `json:"parentId,omitempty"`
		Timestamp time.Time       `json:"timestamp"`
		Type      EntryType       `json:"type,omitempty"`
		Message   json.RawMessage `json:"message,omitempty"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return Entry{}, err
	}
	if probe.Type != "" {
		return decodeV4Line(raw)
	}
	if len(bytesTrimSpace(probe.Message)) == 0 {
		return Entry{}, fmt.Errorf("entry missing message")
	}
	et, msg, comp, err := decodeLegacyMessagePayload(probe.Message)
	if err != nil {
		return Entry{}, err
	}
	return Entry{
		ID:         probe.ID,
		ParentID:   probe.ParentID,
		Timestamp:  probe.Timestamp,
		Type:       et,
		Message:    msg,
		Compaction: comp,
	}, nil
}

func decodeV4Line(raw []byte) (Entry, error) {
	var e Entry
	if err := json.Unmarshal(raw, &e); err != nil {
		return Entry{}, err
	}
	if err := validateEntry(e); err != nil {
		return Entry{}, err
	}
	return e, nil
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func cloneRaw(r json.RawMessage) json.RawMessage {
	if r == nil {
		return nil
	}
	cp := make(json.RawMessage, len(r))
	copy(cp, r)
	return cp
}

func cloneContentBlock(c ContentBlock) ContentBlock {
	c.Arguments = cloneRaw(c.Arguments)
	return c
}

func cloneMessage(m *Message) *Message {
	if m == nil {
		return nil
	}
	cp := *m
	if m.Content != nil {
		cp.Content = make([]ContentBlock, len(m.Content))
		for i, c := range m.Content {
			cp.Content[i] = cloneContentBlock(c)
		}
	}
	if m.Usage != nil {
		u := *m.Usage
		cp.Usage = &u
	}
	cp.Details = cloneRaw(m.Details)
	return &cp
}

func cloneEntry(e Entry) Entry {
	cp := e
	cp.Message = cloneMessage(e.Message)
	if e.ModelChange != nil {
		v := *e.ModelChange
		cp.ModelChange = &v
	}
	if e.ThinkingLevelChange != nil {
		v := *e.ThinkingLevelChange
		cp.ThinkingLevelChange = &v
	}
	if e.Compaction != nil {
		v := *e.Compaction
		v.Details = cloneRaw(v.Details)
		cp.Compaction = &v
	}
	if e.BranchSummary != nil {
		v := *e.BranchSummary
		v.Details = cloneRaw(v.Details)
		cp.BranchSummary = &v
	}
	if e.Usage != nil {
		v := *e.Usage
		v.Metadata = cloneRaw(v.Metadata)
		cp.Usage = &v
	}
	if e.ContextEdit != nil {
		v := *e.ContextEdit
		v.Payload = cloneRaw(v.Payload)
		cp.ContextEdit = &v
	}
	if e.Custom != nil {
		v := *e.Custom
		v.Data = cloneRaw(v.Data)
		cp.Custom = &v
	}
	return cp
}

func cloneEntries(es []Entry) []Entry {
	if es == nil {
		return nil
	}
	out := make([]Entry, len(es))
	for i, e := range es {
		out[i] = cloneEntry(e)
	}
	return out
}

func cloneHeader(h Header) Header {
	h.ActiveTools = slices.Clone(h.ActiveTools)
	return h
}
