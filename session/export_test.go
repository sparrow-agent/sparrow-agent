package session_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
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

func TestExportJSONRedactsRawJSONFields(t *testing.T) {
	store := session.NewMemoryStore()
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	secret1 := "sk-" + strings.Repeat("b", 24)
	secret2 := "ghp_" + strings.Repeat("y", 36)
	secret3 := "AKIA" + strings.Repeat("3", 16)
	secret4 := "xoxb-" + strings.Repeat("8", 15)
	secret5 := "OPENAI_API_KEY=" + secret1

	if _, err := store.Create(session.Header{ID: "redact-json", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	_, err := store.Append("redact-json",
		session.Entry{
			Type: session.EntryTypeMessage,
			Message: &session.Message{
				Role: session.RoleAssistant,
				Content: []session.ContentBlock{
					{Type: session.ContentTypeToolCall, ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"cmd":"curl -H ` + secret1 + `"}`)},
				},
			},
		},
		session.Entry{
			Type: session.EntryTypeMessage,
			Message: &session.Message{
				Role:       session.RoleToolResult,
				ToolCallID: "c1",
				ToolName:   "bash",
				Content:    []session.ContentBlock{{Type: session.ContentTypeText, Text: "ok"}},
				Details:    json.RawMessage(`{"nested":{"token":"` + secret2 + `"}}`),
			},
		},
		session.Entry{
			Type:       session.EntryTypeCompaction,
			Compaction: &session.CompactionData{Summary: "sum", Details: json.RawMessage(`{"secret":"` + secret3 + `"}`)},
		},
		session.Entry{
			Type:          session.EntryTypeBranchSummary,
			BranchSummary: &session.BranchSummaryData{Summary: "bs", Details: json.RawMessage(`{"slack":"` + secret4 + `"}`)},
		},
		session.Entry{
			Type:  session.EntryTypeUsage,
			Usage: &session.UsageEntryData{Source: "subagent", Metadata: json.RawMessage(`{"env":"` + secret5 + `"}`)},
		},
		session.Entry{
			Type:        session.EntryTypeContextEdit,
			ContextEdit: &session.ContextEditData{Op: "edit", Payload: json.RawMessage(`{"k":"` + secret1 + `"}`)},
		},
		session.Entry{
			Type:   session.EntryTypeCustom,
			Custom: &session.CustomData{CustomType: "ext", Data: json.RawMessage(`{"arr":["` + secret2 + `"]}`)},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := store.Export("redact-json", &out, session.ExportOptions{Format: session.FormatJSON, Redact: true}); err != nil {
		t.Fatalf("Export json: %v", err)
	}
	raw := out.String()
	for _, s := range []string{secret1, secret2, secret3, secret4} {
		if strings.Contains(raw, s) {
			t.Errorf("JSON export leaked secret %q:\n%s", s, raw)
		}
	}
	var tr session.Transcript
	if err := json.Unmarshal(out.Bytes(), &tr); err != nil {
		t.Fatalf("redacted JSON is not valid JSON: %v\n%s", err, raw)
	}
}

func TestExportAll8EntryTypesMarkdownAndHTML(t *testing.T) {
	store := session.NewMemoryStore()
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	sec1 := "sk-" + strings.Repeat("z", 24)
	sec2 := "ghp_" + strings.Repeat("q", 36)
	sec3 := "AKIA" + strings.Repeat("7", 16)
	sec4 := "OPENAI_API_KEY=" + sec1

	if _, err := store.Create(session.Header{
		ID:        "all-8-types",
		CreatedAt: now,
		UpdatedAt: now,
		Model:     "gpt-5.4",
		Provider:  "openai",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append("all-8-types",
		session.Entry{
			ID:        "m1",
			Timestamp: now,
			Type:      session.EntryTypeMessage,
			Message: &session.Message{
				Role:    session.RoleUser,
				Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "hello"}},
			},
		},
		session.Entry{
			ID:          "mc1",
			ParentID:    "m1",
			Timestamp:   now.Add(time.Second),
			Type:        session.EntryTypeModelChange,
			ModelChange: &session.ModelChangeData{Provider: "anthropic", Model: "claude-opus-4-8"},
		},
		session.Entry{
			ID:                  "tc1",
			ParentID:            "mc1",
			Timestamp:           now.Add(2 * time.Second),
			Type:                session.EntryTypeThinkingLevelChange,
			ThinkingLevelChange: &session.ThinkingLevelChangeData{Level: "high"},
		},
		session.Entry{
			ID:         "c1",
			ParentID:   "tc1",
			Timestamp:  now.Add(3 * time.Second),
			Type:       session.EntryTypeCompaction,
			Compaction: &session.CompactionData{Summary: "compacted", FirstKeptEntryID: "m1", TokensBefore: 1000},
		},
		session.Entry{
			ID:            "bs1",
			ParentID:      "c1",
			Timestamp:     now.Add(4 * time.Second),
			Type:          session.EntryTypeBranchSummary,
			BranchSummary: &session.BranchSummaryData{FromID: "m1", Summary: "branched"},
		},
		session.Entry{
			ID:        "u1",
			ParentID:  "bs1",
			Timestamp: now.Add(5 * time.Second),
			Type:      session.EntryTypeUsage,
			Usage: &session.UsageEntryData{
				Source:           "compaction",
				Provider:         "openai",
				Model:            "gpt-5.4",
				InputTokens:      120,
				OutputTokens:     45,
				CacheReadTokens:  10,
				EstimatedCostUSD: 0.0125,
				Metadata:         json.RawMessage(`{"tag":"<b>` + sec4 + `</b>"}`),
			},
		},
		session.Entry{
			ID:        "ce1",
			ParentID:  "u1",
			Timestamp: now.Add(6 * time.Second),
			Type:      session.EntryTypeContextEdit,
			ContextEdit: &session.ContextEditData{
				Op:            "redact_block",
				TargetEntryID: "m1",
				Payload:       json.RawMessage(`{"token":"` + sec2 + `"}`),
			},
		},
		session.Entry{
			ID:        "cu1",
			ParentID:  "ce1",
			Timestamp: now.Add(7 * time.Second),
			Type:      session.EntryTypeCustom,
			Custom: &session.CustomData{
				CustomType: "<script>xss</script>-plugin-" + sec3,
				Data:       json.RawMessage(`{"apiKey":"` + sec1 + `"}`),
			},
		},
	); err != nil {
		t.Fatal(err)
	}

	var md bytes.Buffer
	if err := store.Export("all-8-types", &md, session.ExportOptions{Format: session.FormatMarkdown, Redact: true}); err != nil {
		t.Fatalf("Export md: %v", err)
	}
	mdStr := md.String()
	for _, want := range []string{"## user", "## model change", "## thinking level change", "## compaction", "## branch summary", "## usage", "## context edit", "## custom", "120 in, 45 out", "redact_block"} {
		if !strings.Contains(mdStr, want) {
			t.Errorf("markdown missing %q:\n%s", want, mdStr)
		}
	}
	for _, secret := range []string{sec1, sec2, sec3} {
		if strings.Contains(mdStr, secret) {
			t.Errorf("markdown leaked secret %q:\n%s", secret, mdStr)
		}
	}

	var htm bytes.Buffer
	if err := store.Export("all-8-types", &htm, session.ExportOptions{Format: session.FormatHTML, Redact: true}); err != nil {
		t.Fatalf("Export html: %v", err)
	}
	doc := htm.String()
	for _, want := range []string{"User", "Model Change", "Thinking Level Change", "Compaction", "Branch Summary", `<div class="role">Usage</div>`, `<div class="role">Context Edit</div>`, `<div class="role">Custom</div>`, "&lt;script&gt;xss&lt;/script&gt;"} {
		if !strings.Contains(doc, want) {
			t.Errorf("HTML missing %q:\n%s", want, doc)
		}
	}
	if strings.Contains(doc, "<script") || strings.Contains(doc, "<link") || strings.Contains(doc, "http://") || strings.Contains(doc, "https://") {
		t.Errorf("HTML export violated offline/no-script guarantees")
	}
	for _, secret := range []string{sec1, sec2, sec3} {
		if strings.Contains(doc, secret) {
			t.Errorf("HTML leaked secret %q", secret)
		}
	}
}

func TestShareCredentialShapes(t *testing.T) {
	for _, s := range []string{
		`api_key = "sensitive value"`, `export TOKEN='sensitive value'`, `PASSWORD=sensitive`,
		"Authorization: Bearer sensitive", `{"api_key":"sensitive"}`, "password: sensitive",
		"-----BEGIN RSA PRIVATE KEY-----\nsensitive\n-----END RSA PRIVATE KEY-----",
		"github_pat_" + strings.Repeat("sensitive", 4), "AIza" + strings.Repeat("sensitive", 4),
		"https://user:sensitive@example.org",
	} {
		if got := session.RedactText(s); strings.Contains(got, "sensitive") || !strings.Contains(got, "[REDACTED]") {
			t.Errorf("redaction failed for %q: %s", s, got)
		}
	}
	entries := []session.Entry{{Type: session.EntryTypeMessage, Message: &session.Message{Role: session.RoleAssistant, Content: []session.ContentBlock{{Type: session.ContentTypeToolCall, Name: "test", Arguments: json.RawMessage(`{"nested":[{"secretKey":"sensitive","secret_key":"sensitive","access_key_id":"sensitive","secret_key_base":"sensitive","apiKey":"sensitive","password":"sensitive","input_tokens":42}]}`)}}}}}
	for _, write := range []func(io.Writer, session.Header, []session.Entry, session.ExportOptions) error{session.WriteJSON, session.WriteHTML, session.WriteMarkdown} {
		var b bytes.Buffer
		if err := write(&b, session.Header{}, entries, session.ExportOptions{Redact: true}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(b.String(), "sensitive") || !strings.Contains(b.String(), "42") || !strings.Contains(b.String(), "[REDACTED]") {
			t.Fatal(b.String())
		}
	}
}

func TestCredentialAssignmentBoundaries(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`password := "private value"`, "[REDACTED]"},
		{`cfg.APIKey := "private value"`, "[REDACTED]"},
		{`https://example.org/?api_key=private&page=2`, `https://example.org/?[REDACTED]&page=2`},
		{`SECRET_KEY=hidden`, "[REDACTED]"},
		{`secretKey = "hidden value"`, "[REDACTED]"},
		{`ACCESS_KEY_ID=hidden`, "[REDACTED]"},
		{`SECRET_KEY_BASE=hidden`, "[REDACTED]"},
		{`PASSWORD=a&b`, "[REDACTED]"},
		{`TOKEN='a&b' other`, "[REDACTED] other"},
	} {
		if got := session.RedactText(tc.input); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.input, got, tc.want)
		}
	}
	const ordinary = `max_tokens = 4096 input_tokens=42 tokenizer = fast secretary = "Jane"`
	if got := session.RedactText(ordinary); got != ordinary {
		t.Errorf("ordinary options changed: %q", got)
	}
}

func TestJSONExportOmitsSensitiveEndpointAndRespectsSelection(t *testing.T) {
	h := session.Header{BaseURL: "https://user:password@example.org/path-secret?api_key=query-secret", SelectedAt: "tip", ActiveLeaf: "first"}
	entries := []session.Entry{{ID: "first"}, {ID: "tip", ParentID: "first"}}
	for _, redact := range []bool{true, false} {
		var out bytes.Buffer
		if err := session.WriteJSON(&out, h, entries, session.ExportOptions{Redact: redact}); err != nil {
			t.Fatal(err)
		}
		var tr session.Transcript
		if err := json.Unmarshal(out.Bytes(), &tr); err != nil {
			t.Fatal(err)
		}
		if tr.LeafID != "first" {
			t.Fatal("lost active branch")
		}
		if redact && (tr.Header.BaseURL != "" || strings.Contains(out.String(), "secret") || strings.Contains(out.String(), "password")) {
			t.Fatal("redacted export exposed endpoint")
		}
		if !redact && tr.Header.BaseURL != h.BaseURL {
			t.Fatal("unexpected change to raw export")
		}
	}
}
