package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

// statusLineMirror optionally mirrors a Sparrow session into Claude Code JSONL
// transcript shape under $SPARROW_HOME/statusline-claude/projects/sparrow/<id>.jsonl
// for external status line tools written for Claude Code. It is only used when
// [status_line].mirror_transcript = true (default false).

type statusLineMirror struct {
	root      string
	path      string
	sessionID string
	store     *session.Store
	enabled   bool
	gen       uint64
}

// mirrorFileState serializes mirror writes and removals and tracks a per-session
// generation so an in-flight status command that started before a session switch
// cleanup cannot recreate the just-removed old session mirror file.
var mirrorFileState = struct {
	sync.Mutex
	gen map[string]uint64
}{gen: make(map[string]uint64)}

func statusLineMirrorRoot() string {
	if home := os.Getenv("SPARROW_HOME"); home != "" {
		return filepath.Join(home, "statusline-claude")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".sparrow", "statusline-claude")
}

func mirrorSessionPath(root, sessionID string) string {
	if root == "" || sessionID == "" || sessionID == "." || sessionID == ".." || filepath.Base(sessionID) != sessionID {
		return ""
	}
	return filepath.Join(root, "projects", "sparrow", sessionID+".jsonl")
}

func (m Model) statusLineMirror() statusLineMirror {
	if !m.statusLine.mirrorTranscript || m.session == nil || m.session.store == nil || m.session.header.ID == "" {
		return statusLineMirror{}
	}
	root := statusLineMirrorRoot()
	path := mirrorSessionPath(root, m.session.header.ID)
	if root == "" || path == "" {
		return statusLineMirror{}
	}
	mirrorFileState.Lock()
	gen := mirrorFileState.gen[m.session.header.ID]
	mirrorFileState.Unlock()
	return statusLineMirror{
		root:      root,
		path:      path,
		sessionID: m.session.header.ID,
		store:     m.session.store,
		enabled:   true,
		gen:       gen,
	}
}

type mirrorUserMessage struct {
	Role    string `json:"role"`
	Content string `json:"content,omitempty"`
}

type mirrorAssistantMessage struct {
	Role  string       `json:"role"`
	ID    string       `json:"id,omitempty"`
	Model string       `json:"model,omitempty"`
	Usage *mirrorUsage `json:"usage,omitempty"`
}

type mirrorUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
}

type mirrorLine struct {
	Type        string `json:"type"`
	UUID        string `json:"uuid,omitempty"`
	ParentUUID  string `json:"parentUuid,omitempty"`
	Timestamp   string `json:"timestamp"`
	SessionID   string `json:"sessionId,omitempty"`
	Cwd         string `json:"cwd,omitempty"`
	IsSidechain bool   `json:"isSidechain"`
	RequestID   string `json:"requestId,omitempty"`
	Message     any    `json:"message"`
}

func (m statusLineMirror) write() {
	if !m.enabled || m.path == "" || m.store == nil || m.sessionID == "" {
		return
	}
	// Skip the rewrite when the persisted session file has not changed since the
	// mirror was last written.
	sessionPath := filepath.Join(m.store.Dir(), session.FileName(m.sessionID))
	if si, serr := os.Stat(sessionPath); serr == nil {
		if mi, merr := os.Stat(m.path); merr == nil && !mi.ModTime().Before(si.ModTime()) {
			return
		}
	}

	// Load from disk and serialize outside the global lock so a slow read or a
	// large session never blocks tea-goroutine cleanup/remove.
	header, msgs, err := m.store.Load(m.sessionID)
	if err != nil {
		return
	}

	var b strings.Builder
	prevUUID := ""
	modelFallback := header.Model
	baseTS := header.CreatedAt
	for i, msg := range msgs {
		uuid := fmt.Sprintf("%s-%d", m.sessionID, i)
		switch v := msg.(type) {
		case agentcore.UserMessage:
			text := agentcore.ContentToText(v.Content)
			if strings.TrimSpace(text) == "" {
				continue
			}
			ts := baseTS
			if v.Timestamp > 0 {
				ts = time.UnixMilli(v.Timestamp).UTC()
			} else if ts.IsZero() {
				ts = header.UpdatedAt.UTC()
			}
			if ts.IsZero() {
				ts = time.Now().UTC()
			}
			if err := writeMirrorLine(&b, mirrorLine{
				Type: "user", UUID: uuid, ParentUUID: prevUUID,
				Timestamp: ts.Format(time.RFC3339Nano), SessionID: m.sessionID, Cwd: header.Cwd,
				Message: mirrorUserMessage{Role: "user", Content: text},
			}); err != nil {
				return
			}
			prevUUID = uuid
		case agentcore.AssistantMessage:
			ts := header.UpdatedAt.UTC()
			if v.Timestamp > 0 {
				ts = time.UnixMilli(v.Timestamp).UTC()
			}
			if ts.IsZero() {
				ts = time.Now().UTC()
			}
			msgID := v.ResponseID
			if msgID == "" {
				msgID = uuid
			}
			model := v.Model
			if model == "" {
				model = v.ResponseModel
			}
			if model == "" {
				model = modelFallback
			}
			if err := writeMirrorLine(&b, mirrorLine{
				Type: "assistant", UUID: uuid, ParentUUID: prevUUID,
				Timestamp: ts.Format(time.RFC3339Nano), SessionID: m.sessionID, Cwd: header.Cwd,
				RequestID: v.ResponseID,
				Message: mirrorAssistantMessage{
					Role: "assistant", ID: msgID, Model: model, Usage: mirrorUsageFromMessage(v),
				},
			}); err != nil {
				return
			}
			prevUUID = uuid
		}
	}

	// Write the unique temp file outside the global lock as well; only the
	// generation check + atomic rename touch shared state under the lock.
	dir := filepath.Dir(m.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".mirror-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return
	}
	if _, err := tmp.WriteString(b.String()); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}

	mirrorFileState.Lock()
	defer mirrorFileState.Unlock()
	if mirrorFileState.gen[m.sessionID] != m.gen {
		return // superseded by session switch/exit cleanup while preparing temp file
	}
	if err := os.Rename(tmpName, m.path); err != nil {
		return
	}
	cleanup = false
}

// remove deletes ONLY this session's mirror file (and any now-empty leaf
// directories via non-recursive os.Remove); it never removes shared roots or
// other sessions' mirror files.
func (m statusLineMirror) remove() {
	if m.path == "" || m.sessionID == "" || mirrorSessionPath(m.root, m.sessionID) != m.path {
		return
	}
	mirrorFileState.Lock()
	defer mirrorFileState.Unlock()
	mirrorFileState.gen[m.sessionID]++
	_ = os.Remove(m.path)
	dir := filepath.Dir(m.path)
	_ = os.Remove(dir) // non-empty dirs fail harmlessly
}

func writeMirrorLine(b *strings.Builder, line mirrorLine) error {
	data, err := json.Marshal(line)
	if err != nil {
		return err
	}
	b.Write(data)
	b.WriteByte('\n')
	return nil
}

func mirrorUsageFromMessage(msg agentcore.AssistantMessage) *mirrorUsage {
	if msg.Usage == nil {
		return nil
	}
	u := msg.Usage
	input := u.InputTokens
	isAnthropicAPI := strings.EqualFold(msg.API, "anthropic") ||
		(msg.API == "" && strings.EqualFold(msg.Provider, "anthropic")) ||
		u.CacheWriteTokens > 0
	if !isAnthropicAPI {
		input -= u.CacheReadTokens
	}
	if input < 0 {
		input = 0
	}
	return &mirrorUsage{
		InputTokens:              input,
		OutputTokens:             u.OutputTokens,
		CacheCreationInputTokens: u.CacheWriteTokens,
		CacheReadInputTokens:     u.CacheReadTokens,
	}
}
