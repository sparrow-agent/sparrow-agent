package session_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/session"
)

func TestSchemaV4AllEntryTypesRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 18, 9, 15, 0, 0, time.UTC)
	hdr := session.Header{
		Version:          session.SchemaVersion,
		ID:               session.NewID(now),
		CreatedAt:        now,
		UpdatedAt:        now,
		Title:            "Login timeout fix",
		Cwd:              "/workspace/app",
		Model:            "claude-opus-4-8",
		Provider:         "anthropic",
		ThinkingLevel:    "medium",
		SystemPrompt:     "You are sparrow.",
		ParentSession:    "parent-1",
		ContextFrom:      "ctx-1",
		ContextWatermark: 42,
	}

	entries := []session.Entry{
		{
			ID:        "a1b2c3d4",
			Timestamp: now.Add(time.Second),
			Type:      session.EntryTypeMessage,
			Message: &session.Message{
				Role: session.RoleUser,
				Content: []session.ContentBlock{
					{Type: session.ContentTypeText, Text: "Fix timeout"},
					{Type: session.ContentTypeImage, Data: "aGVsbG8=", MimeType: "image/png"},
				},
				Timestamp: now.Add(time.Second).UnixMilli(),
			},
		},
		{
			ID:        "b2c3d4e5",
			ParentID:  "a1b2c3d4",
			Timestamp: now.Add(2 * time.Second),
			Type:      session.EntryTypeMessage,
			Message: &session.Message{
				Role:     session.RoleAssistant,
				Provider: "anthropic",
				Model:    "claude-opus-4-8",
				Content: []session.ContentBlock{
					{Type: session.ContentTypeThinking, Thinking: "Checking auth", ThinkingSignature: "sig1"},
					{Type: session.ContentTypeText, Text: "Checking middleware", TextSignature: "tsig"},
					{Type: session.ContentTypeToolCall, ID: "call_1", Name: "read", Arguments: json.RawMessage(`{"path":"auth.go"}`), ThoughtSignature: "ts1"},
				},
				Usage: &session.MessageUsage{
					InputTokens:      100,
					OutputTokens:     50,
					CacheReadTokens:  80,
					CacheWriteTokens: 20,
					EstimatedCostUSD: 0.0025,
				},
				StopReason: "tool_use",
				Timestamp:  now.Add(2 * time.Second).UnixMilli(),
			},
		},
		{
			ID:        "c3d4e5f6",
			ParentID:  "b2c3d4e5",
			Timestamp: now.Add(3 * time.Second),
			Type:      session.EntryTypeMessage,
			Message: &session.Message{
				Role:       session.RoleToolResult,
				ToolCallID: "call_1",
				ToolName:   "read",
				Content:    []session.ContentBlock{{Type: session.ContentTypeText, Text: "package auth"}},
				Details:    json.RawMessage(`{"lines":12}`),
				Timestamp:  now.Add(3 * time.Second).UnixMilli(),
			},
		},
		{
			ID:          "d4e5f607",
			ParentID:    "c3d4e5f6",
			Timestamp:   now.Add(4 * time.Second),
			Type:        session.EntryTypeModelChange,
			ModelChange: &session.ModelChangeData{Provider: "openai", Model: "gpt-5.4"},
		},
		{
			ID:                  "e5f60718",
			ParentID:            "d4e5f607",
			Timestamp:           now.Add(5 * time.Second),
			Type:                session.EntryTypeThinkingLevelChange,
			ThinkingLevelChange: &session.ThinkingLevelChangeData{Level: "high"},
		},
		{
			ID:        "f6071829",
			ParentID:  "e5f60718",
			Timestamp: now.Add(6 * time.Second),
			Type:      session.EntryTypeCompaction,
			Compaction: &session.CompactionData{
				Summary:          "## Goal\nFix timeout",
				FirstKeptEntryID: "c3d4e5f6",
				TokensBefore:     90000,
				Details:          json.RawMessage(`{"readFiles":["auth.go"]}`),
			},
		},
		{
			ID:        "0718293a",
			ParentID:  "a1b2c3d4",
			Timestamp: now.Add(7 * time.Second),
			Type:      session.EntryTypeBranchSummary,
			BranchSummary: &session.BranchSummaryData{
				FromID:  "f6071829",
				Summary: "Explored JWT TTL",
				Details: json.RawMessage(`{"branch":"a"}`),
			},
		},
		{
			ID:        "18293a4b",
			ParentID:  "0718293a",
			Timestamp: now.Add(8 * time.Second),
			Type:      session.EntryTypeUsage,
			Usage: &session.UsageEntryData{
				Source:           "branch_summary",
				Provider:         "openai",
				Model:            "gpt-5.4",
				InputTokens:      500,
				OutputTokens:     120,
				CacheReadTokens:  300,
				CacheWriteTokens: 50,
				EstimatedCostUSD: 0.0018,
				Metadata:         json.RawMessage(`{"step":"summarize"}`),
			},
		},
		{
			ID:        "293a4b5c",
			ParentID:  "18293a4b",
			Timestamp: now.Add(9 * time.Second),
			Type:      session.EntryTypeContextEdit,
			ContextEdit: &session.ContextEditData{
				Op:            "drop_tool_output",
				TargetEntryID: "c3d4e5f6",
				Payload:       json.RawMessage(`{"reason":"manual"}`),
			},
		},
		{
			ID:        "3a4b5c6d",
			ParentID:  "293a4b5c",
			Timestamp: now.Add(10 * time.Second),
			Type:      session.EntryTypeCustom,
			Custom: &session.CustomData{
				CustomType: "bookmark",
				Data:       json.RawMessage(`{"label":"baseline"}`),
			},
		},
	}

	var buf bytes.Buffer
	if err := session.WriteJSONL(&buf, hdr, entries); err != nil {
		t.Fatalf("WriteJSONL: %v", err)
	}

	gotHdr, gotEntries, err := session.ReadJSONL(&buf)
	if err != nil {
		t.Fatalf("ReadJSONL: %v", err)
	}
	if gotHdr.Version != session.SchemaVersion {
		t.Fatalf("version = %d, want %d", gotHdr.Version, session.SchemaVersion)
	}
	if gotHdr.Title != hdr.Title || gotHdr.Cwd != hdr.Cwd || gotHdr.ThinkingLevel != hdr.ThinkingLevel {
		t.Fatalf("header mismatch: got %+v, want %+v", gotHdr, hdr)
	}
	if gotHdr.ContextFrom != hdr.ContextFrom || gotHdr.ContextWatermark != hdr.ContextWatermark {
		t.Fatalf("context inheritance mismatch: got (%q,%d)", gotHdr.ContextFrom, gotHdr.ContextWatermark)
	}
	if len(gotEntries) != len(entries) {
		t.Fatalf("entry count = %d, want %d", len(gotEntries), len(entries))
	}
	for i := range entries {
		if gotEntries[i].ID != entries[i].ID || gotEntries[i].ParentID != entries[i].ParentID || gotEntries[i].Type != entries[i].Type {
			t.Errorf("entry[%d] mismatch: got (%s,%s,%s) want (%s,%s,%s)",
				i, gotEntries[i].ID, gotEntries[i].ParentID, gotEntries[i].Type,
				entries[i].ID, entries[i].ParentID, entries[i].Type)
		}
	}
	if gotEntries[1].Message.Usage == nil || gotEntries[1].Message.Usage.CacheReadTokens != 80 {
		t.Errorf("assistant cacheReadTokens = %+v", gotEntries[1].Message.Usage)
	}
	if gotEntries[5].Compaction == nil || gotEntries[5].Compaction.FirstKeptEntryID != "c3d4e5f6" {
		t.Errorf("compaction = %+v", gotEntries[5].Compaction)
	}
	if gotEntries[6].BranchSummary == nil || gotEntries[6].BranchSummary.FromID != "f6071829" {
		t.Errorf("branchSummary = %+v", gotEntries[6].BranchSummary)
	}
	if gotEntries[7].Usage == nil || gotEntries[7].Usage.Source != "branch_summary" {
		t.Errorf("usage = %+v", gotEntries[7].Usage)
	}
	if gotEntries[8].ContextEdit == nil || gotEntries[8].ContextEdit.Op != "drop_tool_output" {
		t.Errorf("contextEdit = %+v", gotEntries[8].ContextEdit)
	}
	if gotEntries[9].Custom == nil || gotEntries[9].Custom.CustomType != "bookmark" {
		t.Errorf("custom = %+v", gotEntries[9].Custom)
	}
}

func TestReadJSONLLegacyMigrations(t *testing.T) {
	t.Run("v1 bare messages", func(t *testing.T) {
		raw := `{"version":1,"id":"s1","createdAt":"2026-07-10T00:00:00Z","updatedAt":"2026-07-10T00:00:00Z"}` + "\n" +
			`{"role":"user","content":[{"type":"text","text":"hello"}]}` + "\n" +
			`{"role":"assistant","content":[{"type":"text","text":"world"}],"stopReason":"end_turn"}` + "\n"
		h, es, err := session.ReadJSONL(strings.NewReader(raw))
		if err != nil {
			t.Fatalf("ReadJSONL v1: %v", err)
		}
		if h.Version != 1 || len(es) != 2 {
			t.Fatalf("got version=%d len=%d", h.Version, len(es))
		}
		if es[0].Type != session.EntryTypeMessage || es[0].ParentID != "" || es[0].ID == "" {
			t.Errorf("entry[0] = %+v", es[0])
		}
		if es[1].ParentID != es[0].ID || es[1].Message.Text() != "world" {
			t.Errorf("entry[1] = %+v", es[1])
		}
	})

	t.Run("v2 bare compaction message", func(t *testing.T) {
		raw := `{"version":2,"id":"s2","createdAt":"2026-07-10T00:00:00Z","updatedAt":"2026-07-10T00:00:00Z"}` + "\n" +
			`{"role":"compaction","summary":"compacted","tokensBefore":12000}` + "\n" +
			`{"role":"user","content":[{"type":"text","text":"next"}]}` + "\n"
		_, es, err := session.ReadJSONL(strings.NewReader(raw))
		if err != nil {
			t.Fatalf("ReadJSONL v2: %v", err)
		}
		if len(es) != 2 {
			t.Fatalf("len = %d, want 2", len(es))
		}
		if es[0].Type != session.EntryTypeCompaction || es[0].Compaction == nil || es[0].Compaction.Summary != "compacted" {
			t.Errorf("entry[0] = %+v", es[0])
		}
		if es[1].ParentID != es[0].ID {
			t.Errorf("entry[1].ParentID = %q, want %q", es[1].ParentID, es[0].ID)
		}
	})

	t.Run("v3 wrapped entries without top-level type", func(t *testing.T) {
		raw := `{"version":3,"id":"s3","createdAt":"2026-07-17T00:00:00Z","updatedAt":"2026-07-17T00:00:00Z","cwd":"/proj"}` + "\n" +
			`{"id":"e1","timestamp":"2026-07-17T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":"q"}]}}` + "\n" +
			`{"id":"e2","parentId":"e1","timestamp":"2026-07-17T00:00:02Z","message":{"role":"compaction","summary":"s","tokensBefore":500}}` + "\n" +
			`{"id":"e3","parentId":"e2","timestamp":"2026-07-17T00:00:03Z","message":{"role":"assistant","content":[{"type":"text","text":"a"}]}}` + "\n"
		h, es, err := session.ReadJSONL(strings.NewReader(raw))
		if err != nil {
			t.Fatalf("ReadJSONL v3: %v", err)
		}
		if h.Version != 3 || h.Cwd != "/proj" || len(es) != 3 {
			t.Fatalf("got header=%+v len=%d", h, len(es))
		}
		if es[0].Type != session.EntryTypeMessage || es[1].Type != session.EntryTypeCompaction || es[2].Type != session.EntryTypeMessage {
			t.Errorf("types = [%s %s %s]", es[0].Type, es[1].Type, es[2].Type)
		}
		if es[1].Compaction.FirstKeptEntryID != "" || es[1].Compaction.TokensBefore != 500 {
			t.Errorf("compaction = %+v", es[1].Compaction)
		}
	})
}

func TestReadJSONLRejectsUnsupportedVersionAndUnknownType(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		wantErr error
	}{
		{
			name:    "version 99",
			input:   `{"version":99,"id":"x","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}` + "\n",
			wantErr: session.ErrUnsupportedVersion,
		},
		{
			name:    "version 0",
			input:   `{"version":0,"id":"x","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}` + "\n",
			wantErr: session.ErrUnsupportedVersion,
		},
		{
			name: "unknown v4 type",
			input: `{"version":4,"id":"x","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}` + "\n" +
				`{"id":"e1","timestamp":"2026-01-01T00:00:01Z","type":"alien_event"}` + "\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := session.ReadJSONL(strings.NewReader(tc.input))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want errors.Is(_, %v)", err, tc.wantErr)
			}
		})
	}
}

func TestMalformedToolCallArgumentsSurviveRoundTrip(t *testing.T) {
	now := time.Now().UTC()
	hdr := session.Header{ID: "malformed", CreatedAt: now, UpdatedAt: now}
	entries := []session.Entry{
		{
			ID:        "e1",
			Timestamp: now,
			Type:      session.EntryTypeMessage,
			Message: &session.Message{
				Role: session.RoleAssistant,
				Content: []session.ContentBlock{
					{Type: session.ContentTypeToolCall, ID: "c1", Name: "todo", Arguments: json.RawMessage(`{"broken": []{}`)},
					{Type: session.ContentTypeToolCall, ID: "c2", Name: "ping"},
				},
			},
		},
	}
	var buf bytes.Buffer
	if err := session.WriteJSONL(&buf, hdr, entries); err != nil {
		t.Fatalf("WriteJSONL: %v", err)
	}
	_, got, err := session.ReadJSONL(&buf)
	if err != nil {
		t.Fatalf("ReadJSONL: %v", err)
	}
	calls := got[0].Message.ToolCalls()
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	if string(calls[1].Arguments) != "{}" {
		t.Errorf("empty args serialized as %s, want {}", calls[1].Arguments)
	}
}

func TestValidateSessionIDRejectsPathTraversal(t *testing.T) {
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	created, err := store.Create(session.Header{})
	if err != nil || created.ID == "" {
		t.Fatalf("Create with empty ID should auto-generate ID, got (%+v, %v)", created, err)
	}
	badIDs := []string{"", ".", "..", "../escape", "dir/id", `dir\id`, "bad\x00id"}
	for _, id := range badIDs {
		if id != "" {
			if _, err := store.Create(session.Header{ID: id}); !errors.Is(err, session.ErrInvalidSessionID) {
				t.Errorf("Create(%q) err = %v, want ErrInvalidSessionID", id, err)
			}
		}
		if _, err := store.Get(id); !errors.Is(err, session.ErrInvalidSessionID) {
			t.Errorf("Get(%q) err = %v, want ErrInvalidSessionID", id, err)
		}
		if _, err := store.Append(id); !errors.Is(err, session.ErrInvalidSessionID) {
			t.Errorf("Append(%q) err = %v, want ErrInvalidSessionID", id, err)
		}
		if err := store.Delete(id); !errors.Is(err, session.ErrInvalidSessionID) {
			t.Errorf("Delete(%q) err = %v, want ErrInvalidSessionID", id, err)
		}
	}
}
