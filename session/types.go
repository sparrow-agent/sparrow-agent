package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// SchemaVersion is the current JSONL session file schema version written by
// this package. Older v1, v2, and v3 files remain readable on load; versions
// greater than SchemaVersion are rejected with ErrUnsupportedVersion.
const SchemaVersion = 4

// EntryType discriminates the payload kind stored in an Entry line.
type EntryType string

const (
	EntryTypeMessage             EntryType = "message"
	EntryTypeModelChange         EntryType = "model_change"
	EntryTypeThinkingLevelChange EntryType = "thinking_level_change"
	EntryTypeCompaction          EntryType = "compaction"
	EntryTypeBranchSummary       EntryType = "branch_summary"
	EntryTypeUsage               EntryType = "usage"
	EntryTypeContextEdit         EntryType = "context_edit"
	EntryTypeCustom              EntryType = "custom"
)

// Role identifies the author role of a persisted Message.
type Role string

const (
	RoleUser       Role = "user"
	RoleAssistant  Role = "assistant"
	RoleToolResult Role = "toolResult"
)

// ContentType identifies the block kind inside Message.Content.
type ContentType string

const (
	ContentTypeText     ContentType = "text"
	ContentTypeThinking ContentType = "thinking"
	ContentTypeToolCall ContentType = "toolCall"
	ContentTypeImage    ContentType = "image"
)

// Header is the first line of a session JSONL file.
type Header struct {
	// A selection is valid until another entry is appended. SelectedAt is the
	// physical tail at selection time, allowing an explicitly empty ActiveLeaf.
	SelectedAt       string    `json:"selectedAt,omitempty"`
	ActiveLeaf       string    `json:"activeLeaf,omitempty"`
	Version          int       `json:"version"`
	ID               string    `json:"id"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
	Title            string    `json:"title,omitempty"`
	Cwd              string    `json:"cwd,omitempty"`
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
	ContextFrom      string    `json:"contextFrom,omitempty"`
	ContextWatermark int       `json:"contextWatermark,omitempty"`
}

// Entry is one tree node in a session JSONL file (line 2+).
type Entry struct {
	ID        string    `json:"id"`
	ParentID  string    `json:"parentId,omitempty"`
	Timestamp time.Time `json:"timestamp"`
	Type      EntryType `json:"type"`

	Message             *Message                 `json:"message,omitempty"`
	ModelChange         *ModelChangeData         `json:"modelChange,omitempty"`
	ThinkingLevelChange *ThinkingLevelChangeData `json:"thinkingLevelChange,omitempty"`
	Compaction          *CompactionData          `json:"compaction,omitempty"`
	BranchSummary       *BranchSummaryData       `json:"branchSummary,omitempty"`
	Usage               *UsageEntryData          `json:"usage,omitempty"`
	ContextEdit         *ContextEditData         `json:"contextEdit,omitempty"`
	Custom              *CustomData              `json:"custom,omitempty"`
}

// ContentBlock represents one content block inside a Message.
type ContentBlock struct {
	Type              ContentType     `json:"type"`
	Text              string          `json:"text,omitempty"`
	TextSignature     string          `json:"textSignature,omitempty"`
	Thinking          string          `json:"thinking,omitempty"`
	ThinkingSignature string          `json:"thinkingSignature,omitempty"`
	Redacted          bool            `json:"redacted,omitempty"`
	ID                string          `json:"id,omitempty"`
	Name              string          `json:"name,omitempty"`
	Arguments         json.RawMessage `json:"arguments,omitempty"`
	ThoughtSignature  string          `json:"thoughtSignature,omitempty"`
	Data              string          `json:"data,omitempty"`
	MimeType          string          `json:"mimeType,omitempty"`
}

// MarshalJSON encodes ContentBlock while ensuring malformed or empty tool-call
// arguments never abort session persistence.
func (c ContentBlock) MarshalJSON() ([]byte, error) {
	type wire ContentBlock
	w := wire(c)
	if w.Type == ContentTypeToolCall {
		args := w.Arguments
		if len(bytes.TrimSpace(args)) == 0 {
			args = json.RawMessage("{}")
		} else if !json.Valid(args) {
			s, err := json.Marshal(string(args))
			if err != nil {
				return nil, fmt.Errorf("session: encode invalid tool arguments: %w", err)
			}
			args = s
		}
		w.Arguments = args
	}
	return json.Marshal(w)
}

// MessageUsage holds token and cost accounting attached to an assistant message.
type MessageUsage struct {
	InputTokens      int     `json:"inputTokens"`
	OutputTokens     int     `json:"outputTokens"`
	CacheReadTokens  int     `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int     `json:"cacheWriteTokens,omitempty"`
	EstimatedCostUSD float64 `json:"estimatedCostUsd,omitempty"`
}

// Message represents a persisted user, assistant, or toolResult message.
type Message struct {
	Role          Role            `json:"role"`
	Content       []ContentBlock  `json:"content"`
	API           string          `json:"api,omitempty"`
	Provider      string          `json:"provider,omitempty"`
	Model         string          `json:"model,omitempty"`
	Usage         *MessageUsage   `json:"usage,omitempty"`
	StopReason    string          `json:"stopReason,omitempty"`
	ErrorMessage  string          `json:"errorMessage,omitempty"`
	ResponseModel string          `json:"responseModel,omitempty"`
	ResponseID    string          `json:"responseId,omitempty"`
	ToolCallID    string          `json:"toolCallId,omitempty"`
	ToolName      string          `json:"toolName,omitempty"`
	Details       json.RawMessage `json:"details,omitempty"`
	IsError       bool            `json:"isError,omitempty"`
	Timestamp     int64           `json:"timestamp"`
}

// Text concatenates all ContentTypeText blocks in the message.
func (m Message) Text() string {
	var b strings.Builder
	for _, c := range m.Content {
		if c.Type == ContentTypeText {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// ToolCalls returns all ContentTypeToolCall blocks in order.
func (m Message) ToolCalls() []ContentBlock {
	var calls []ContentBlock
	for _, c := range m.Content {
		if c.Type == ContentTypeToolCall {
			calls = append(calls, c)
		}
	}
	return calls
}

// ModelChangeData records a model/provider switch along a branch.
type ModelChangeData struct {
	Provider   string `json:"provider,omitempty"`
	Model      string `json:"model"`
	ModelAlias string `json:"modelAlias,omitempty"`
}

// ThinkingLevelChangeData records a reasoning-effort change along a branch.
type ThinkingLevelChangeData struct {
	Level string `json:"level"`
}

// CompactionData records a non-destructive context compaction checkpoint.
type CompactionData struct {
	Summary          string          `json:"summary"`
	FirstKeptEntryID string          `json:"firstKeptEntryId,omitempty"`
	TokensBefore     int             `json:"tokensBefore,omitempty"`
	Details          json.RawMessage `json:"details,omitempty"`
}

// BranchSummaryData records a summary of an abandoned branch when switching leaves.
type BranchSummaryData struct {
	FromID  string          `json:"fromId,omitempty"`
	Summary string          `json:"summary"`
	Details json.RawMessage `json:"details,omitempty"`
}

// UsageEntryData records non-message token/cost usage (e.g. compaction, branch_summary, subagent).
type UsageEntryData struct {
	Source           string          `json:"source,omitempty"`
	Provider         string          `json:"provider,omitempty"`
	Model            string          `json:"model,omitempty"`
	InputTokens      int             `json:"inputTokens,omitempty"`
	OutputTokens     int             `json:"outputTokens,omitempty"`
	CacheReadTokens  int             `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int             `json:"cacheWriteTokens,omitempty"`
	EstimatedCostUSD float64         `json:"estimatedCostUsd,omitempty"`
	Metadata         json.RawMessage `json:"metadata,omitempty"`
}

// ContextEditData is reserved for lossless context-editing operations.
type ContextEditData struct {
	Op            string          `json:"op"`
	TargetEntryID string          `json:"targetEntryId,omitempty"`
	Payload       json.RawMessage `json:"payload,omitempty"`
}

// CustomData holds arbitrary extension-defined structured entries.
type CustomData struct {
	CustomType string          `json:"customType"`
	Data       json.RawMessage `json:"data,omitempty"`
}

// Summary is the lightweight session listing view returned by Store.List and Store.Fork.
type Summary struct {
	ID            string    `json:"id"`
	Title         string    `json:"title"`
	Cwd           string    `json:"cwd,omitempty"`
	Model         string    `json:"model,omitempty"`
	Provider      string    `json:"provider,omitempty"`
	ThinkingLevel string    `json:"thinkingLevel,omitempty"`
	ParentSession string    `json:"parentSession,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
	MessageCount  int       `json:"messageCount"`
	EntryCount    int       `json:"entryCount"`
	LeafID        string    `json:"leafId,omitempty"`
}

// ProjectGroup groups session summaries by normalized working directory.
type ProjectGroup struct {
	Cwd      string    `json:"cwd"`
	Sessions []Summary `json:"sessions"`
}

// Transcript is the complete loaded session returned by Store.Get.
type Transcript struct {
	Header  Header  `json:"header"`
	Entries []Entry `json:"entries"`
	LeafID  string  `json:"leafId,omitempty"`
}

// BranchResolution is the reconstructed linear branch and active configuration
// produced by Store.ResolveBranch / ResolveBranchEntries.
type BranchResolution struct {
	LeafID              string   `json:"leafId,omitempty"`
	Path                []Entry  `json:"path"`
	ContextEntries      []Entry  `json:"contextEntries"`
	ActiveModel         string   `json:"activeModel,omitempty"`
	ActiveModelAlias    string   `json:"activeModelAlias,omitempty"`
	ActiveProvider      string   `json:"activeProvider,omitempty"`
	ActiveThinkingLevel string   `json:"activeThinkingLevel,omitempty"`
	ActiveTools         []string `json:"activeTools,omitempty"`
	HasActiveTools      bool     `json:"hasActiveTools,omitempty"`
}

// ListFilter filters and paginates Store.List results.
type ListFilter struct {
	Cwd        string
	IncludeAll bool
	Limit      int
	Offset     int
}

// ForkOptions configures Store.Fork.
type ForkOptions struct {
	Cwd   string
	Title string
}

// ExportFormat identifies the target output format for Store.Export.
type ExportFormat string

const (
	FormatMarkdown ExportFormat = "md"
	FormatJSON     ExportFormat = "json"
	FormatJSONL    ExportFormat = "jsonl"
	FormatHTML     ExportFormat = "html"
)

// ExportOptions controls Store.Export rendering and redaction.
type ExportOptions struct {
	Format              ExportFormat
	Redact              bool
	IncludeSystemPrompt bool
	LeafID              string
}

// BranchSummarizer generates a summary string for entries from an abandoned branch.
type BranchSummarizer func(ctx context.Context, abandoned []Entry) (string, error)

func validateEntry(e Entry) error {
	switch e.Type {
	case EntryTypeMessage:
		if e.Message == nil {
			return fmt.Errorf("session: message entry missing message payload")
		}
		switch e.Message.Role {
		case RoleUser, RoleAssistant, RoleToolResult:
		default:
			return fmt.Errorf("session: invalid message role %q", e.Message.Role)
		}
	case EntryTypeModelChange:
		if e.ModelChange == nil {
			return fmt.Errorf("session: model_change entry missing modelChange payload")
		}
		if e.ModelChange.Model == "" {
			return fmt.Errorf("session: model_change entry missing model")
		}
	case EntryTypeThinkingLevelChange:
		if e.ThinkingLevelChange == nil {
			return fmt.Errorf("session: thinking_level_change entry missing thinkingLevelChange payload")
		}
		if e.ThinkingLevelChange.Level == "" {
			return fmt.Errorf("session: thinking_level_change entry missing level")
		}
	case EntryTypeCompaction:
		if e.Compaction == nil {
			return fmt.Errorf("session: compaction entry missing compaction payload")
		}
	case EntryTypeBranchSummary:
		if e.BranchSummary == nil {
			return fmt.Errorf("session: branch_summary entry missing branchSummary payload")
		}
	case EntryTypeUsage:
		if e.Usage == nil {
			return fmt.Errorf("session: usage entry missing usage payload")
		}
	case EntryTypeContextEdit:
		if e.ContextEdit == nil {
			return fmt.Errorf("session: context_edit entry missing contextEdit payload")
		}
		if e.ContextEdit.Op == "" {
			return fmt.Errorf("session: context_edit entry missing op")
		}
	case EntryTypeCustom:
		if e.Custom == nil {
			return fmt.Errorf("session: custom entry missing custom payload")
		}
		if e.Custom.CustomType == "" {
			return fmt.Errorf("session: custom entry missing customType")
		}
	default:
		return fmt.Errorf("session: unknown entry type %q", e.Type)
	}
	return nil
}
