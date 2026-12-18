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

func TestExportAllFormatsAndOptions(t *testing.T) {
	store := session.NewMemoryStore()
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	secret := "sk-" + strings.Repeat("a", 24)
	ghToken := "ghp_" + strings.Repeat("x", 36)

	_, err := store.Create(session.Header{
		ID:           "exp-1",
		CreatedAt:    now,
		UpdatedAt:    now,
		Model:        "claude-opus-4-8",
		Provider:     "anthropic",
		SystemPrompt: "System secret " + secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := store.Append("exp-1",
		session.Entry{
			ID:        "u1",
			Timestamp: now.Add(time.Second),
			Type:      session.EntryTypeMessage,
			Message: &session.Message{
				Role:    session.RoleUser,
				Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "<script>alert('xss')</script> token=" + ghToken}},
			},
		},
		session.Entry{
			ID:        "a1",
			ParentID:  "u1",
			Timestamp: now.Add(2 * time.Second),
			Type:      session.EntryTypeMessage,
			Message: &session.Message{
				Role:    session.RoleAssistant,
				Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "Using " + secret}},
			},
		},
		// Sibling branch off u1
		session.Entry{
			ID:        "b1",
			ParentID:  "u1",
			Timestamp: now.Add(3 * time.Second),
			Type:      session.EntryTypeMessage,
			Message: &session.Message{
				Role:    session.RoleUser,
				Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "branch b1"}},
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	// Markdown redacted without system prompt, branch u1->a1 only
	var md bytes.Buffer
	if err := store.Export("exp-1", &md, session.ExportOptions{
		Format: session.FormatMarkdown,
		Redact: true,
		LeafID: entries[1].ID,
	}); err != nil {
		t.Fatalf("Export md: %v", err)
	}
	mdStr := md.String()
	if strings.Contains(mdStr, secret) || strings.Contains(mdStr, ghToken) {
		t.Errorf("markdown leaked secret: %s", mdStr)
	}
	if strings.Contains(mdStr, "branch b1") {
		t.Errorf("branch-only export included sibling branch: %s", mdStr)
	}
	if strings.Contains(mdStr, "## System prompt") {
		t.Errorf("unexpected system prompt in markdown")
	}

	// JSON structured transcript
	var js bytes.Buffer
	if err := store.Export("exp-1", &js, session.ExportOptions{
		Format: session.FormatJSON,
		Redact: true,
	}); err != nil {
		t.Fatalf("Export json: %v", err)
	}
	var tr session.Transcript
	if err := json.Unmarshal(js.Bytes(), &tr); err != nil {
		t.Fatalf("Unmarshal exported json: %v", err)
	}
	if len(tr.Entries) != 3 || tr.Header.SystemPrompt != "" {
		t.Errorf("json transcript = %+v", tr)
	}
	if strings.Contains(js.String(), secret) {
		t.Errorf("json leaked secret")
	}

	// JSONL lossless rejects Redact=true
	var jl bytes.Buffer
	if err := store.Export("exp-1", &jl, session.ExportOptions{Format: session.FormatJSONL, Redact: true}); err == nil {
		t.Fatal("expected error for redacted JSONL")
	}
	if err := store.Export("exp-1", &jl, session.ExportOptions{Format: session.FormatJSONL}); err != nil {
		t.Fatalf("Export jsonl: %v", err)
	}
	_, backEntries, err := session.ReadJSONL(&jl)
	if err != nil || len(backEntries) != 3 {
		t.Fatalf("ReadJSONL roundtrip = len %d, err %v", len(backEntries), err)
	}

	// HTML self-contained & XSS-escaped
	var htm bytes.Buffer
	if err := store.Export("exp-1", &htm, session.ExportOptions{
		Format:              session.FormatHTML,
		Redact:              true,
		IncludeSystemPrompt: true,
	}); err != nil {
		t.Fatalf("Export html: %v", err)
	}
	doc := htm.String()
	if strings.Contains(doc, "<script") || strings.Contains(doc, "<link") || strings.Contains(doc, "http://") || strings.Contains(doc, "https://") {
		t.Errorf("HTML export violated offline/no-script guarantees")
	}
	if !strings.Contains(doc, "&lt;script&gt;alert") {
		t.Errorf("HTML export did not escape script tag")
	}
	if strings.Contains(doc, secret) || strings.Contains(doc, ghToken) {
		t.Errorf("HTML export leaked secret")
	}

	// Unknown LeafID -> ErrEntryNotFound
	if err := store.Export("exp-1", &md, session.ExportOptions{Format: session.FormatMarkdown, LeafID: "missing"}); !errors.Is(err, session.ErrEntryNotFound) {
		t.Errorf("unknown LeafID err = %v, want ErrEntryNotFound", err)
	}
}
