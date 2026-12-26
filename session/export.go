package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const redactPlaceholder = "[REDACTED]"

// Use the same credential names for free text and structured tool data.
// Match complete credential words plus common compound forms (secretKey,
// SECRET_KEY_BASE, ACCESS_KEY_ID), without treating token counts as secrets.
const credentialName = `[a-z0-9_.-]*(?:api[_-]?key|access[_-]?key|token|secret|password|passwd|authorization|private[_-]?key)` +
	`(?:[_-]?(?:key|id|base|value|[0-9]+))*`

// Query values end at the next parameter. In free text an ampersand can
// instead be part of a password.
var credentialParam = regexp.MustCompile(`(?i)([?&])` + credentialName + `=[^&\s"']+`)

var sensitiveKey = regexp.MustCompile(`(?i)^` + credentialName + `$`)

var redactionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
	regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/?#@]+@`),
	regexp.MustCompile(`(?i)["']?\b` + credentialName + `["']?\s*(?::=|=|:)\s*(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|(?:bearer|basic)\s+[^\s"',;]+|[^\s"',;]+)`),
	regexp.MustCompile(`(?i)\bBearer[ \t]+[a-z0-9._~+/-]+=*`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{16,}`),
	regexp.MustCompile(`AIza[A-Za-z0-9_-]{30,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{8,}`),
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
	regexp.MustCompile(`xox[abprs]-[A-Za-z0-9-]{10,}`),
}

// RedactText replaces credential-shaped substrings with [REDACTED].
func RedactText(s string) string {
	s = credentialParam.ReplaceAllString(s, "${1}"+redactPlaceholder)
	for _, re := range redactionPatterns {
		s = re.ReplaceAllString(s, redactPlaceholder)
	}
	return s
}

// ExportFormatFromPath infers an ExportFormat from an output file extension.
func ExportFormatFromPath(outPath string) ExportFormat {
	switch strings.ToLower(filepath.Ext(outPath)) {
	case ".html", ".htm":
		return FormatHTML
	case ".jsonl":
		return FormatJSONL
	case ".json":
		return FormatJSON
	default:
		return FormatMarkdown
	}
}

func normalizeExportFormat(format ExportFormat) ExportFormat {
	switch strings.ToLower(strings.TrimPrefix(string(format), ".")) {
	case "", "md", "markdown":
		return FormatMarkdown
	case "json":
		return FormatJSON
	case "jsonl":
		return FormatJSONL
	case "html", "htm":
		return FormatHTML
	default:
		return format
	}
}

func validateExportOptions(opts ExportOptions) error {
	f := normalizeExportFormat(opts.Format)
	switch f {
	case FormatMarkdown, FormatJSON, FormatHTML:
		return nil
	case FormatJSONL:
		if opts.Redact {
			return fmt.Errorf("session: redaction does not apply to lossless JSONL export")
		}
		return nil
	default:
		return fmt.Errorf("session: unknown export format %q (want md, json, jsonl, or html)", opts.Format)
	}
}

func exportTranscript(tr *Transcript, w io.Writer, opts ExportOptions) error {
	entries := tr.Entries
	if opts.LeafID != "" {
		found := false
		for _, e := range entries {
			if e.ID == opts.LeafID {
				found = true
				break
			}
		}
		if !found {
			return fmtEntryNotFound(opts.LeafID)
		}
		entries = PathToLeaf(entries, opts.LeafID)
	}

	switch normalizeExportFormat(opts.Format) {
	case FormatMarkdown:
		return WriteMarkdown(w, tr.Header, entries, opts)
	case FormatJSON:
		return WriteJSON(w, tr.Header, entries, opts)
	case FormatJSONL:
		return WriteJSONL(w, tr.Header, entries)
	case FormatHTML:
		return WriteHTML(w, tr.Header, entries, opts)
	default:
		return fmt.Errorf("session: unknown export format %q", opts.Format)
	}
}

// WriteMarkdown writes header + entries as a shareable Markdown transcript.
func WriteMarkdown(w io.Writer, header Header, entries []Entry, opts ExportOptions) error {
	redact := func(s string) string {
		if opts.Redact {
			return RedactText(s)
		}
		return s
	}

	if _, err := fmt.Fprintf(w, "# Session %s\n\n", redact(header.ID)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "- Created: %s\n", header.CreatedAt.UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	if header.Model != "" {
		if _, err := fmt.Fprintf(w, "- Model: %s\n", redact(header.Model)); err != nil {
			return err
		}
	}
	if header.Provider != "" {
		if _, err := fmt.Fprintf(w, "- Provider: %s\n", redact(header.Provider)); err != nil {
			return err
		}
	}
	if header.SystemPrompt != "" && opts.IncludeSystemPrompt {
		if _, err := fmt.Fprintf(w, "\n## System prompt\n\n%s\n", redact(header.SystemPrompt)); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(w, "\n---\n\n"); err != nil {
		return err
	}

	for _, e := range entries {
		var role, text string
		switch e.Type {
		case EntryTypeMessage:
			if e.Message == nil {
				continue
			}
			switch e.Message.Role {
			case RoleUser:
				role = "user"
				text = e.Message.Text()
			case RoleAssistant:
				role = "assistant"
				text = e.Message.Text()
				for _, call := range e.Message.ToolCalls() {
					text += fmt.Sprintf("\n\n> tool call: `%s`(%s)", call.Name, formatRawPayload(call.Arguments, opts.Redact, redact))
				}
			case RoleToolResult:
				role = "tool result (" + e.Message.ToolName + ")"
				text = e.Message.Text()
			default:
				role = string(e.Message.Role)
			}
		case EntryTypeCompaction:
			if e.Compaction == nil {
				continue
			}
			role = "compaction"
			text = e.Compaction.Summary
		case EntryTypeBranchSummary:
			if e.BranchSummary == nil {
				continue
			}
			role = "branch summary"
			text = e.BranchSummary.Summary
		case EntryTypeModelChange:
			if e.ModelChange == nil {
				continue
			}
			role = "model change"
			if e.ModelChange.Provider != "" {
				text = e.ModelChange.Provider + "/" + e.ModelChange.Model
			} else {
				text = e.ModelChange.Model
			}
		case EntryTypeThinkingLevelChange:
			if e.ThinkingLevelChange == nil {
				continue
			}
			role = "thinking level change"
			text = e.ThinkingLevelChange.Level
		case EntryTypeUsage:
			if e.Usage == nil {
				continue
			}
			role = "usage"
			text = formatUsageText(e.Usage, opts.Redact, redact)
		case EntryTypeContextEdit:
			if e.ContextEdit == nil {
				continue
			}
			role = "context edit"
			text = formatContextEditText(e.ContextEdit, opts.Redact, redact)
		case EntryTypeCustom:
			if e.Custom == nil {
				continue
			}
			role = "custom"
			text = formatCustomText(e.Custom, opts.Redact, redact)
		default:
			continue
		}
		if text == "" {
			text = "_(no text)_"
		}
		if _, err := fmt.Fprintf(w, "## %s\n\n%s\n\n", redact(role), redact(text)); err != nil {
			return err
		}
	}
	return nil
}

// WriteJSON writes a structured JSON Transcript document.
func WriteJSON(w io.Writer, header Header, entries []Entry, opts ExportOptions) error {
	h := cloneHeader(header)
	es := cloneEntries(entries)
	if !opts.IncludeSystemPrompt {
		h.SystemPrompt = ""
	}
	if opts.Redact {
		h.ID = RedactText(h.ID)
		h.ParentSession = RedactText(h.ParentSession)
		h.Model = RedactText(h.Model)
		h.ModelAlias = RedactText(h.ModelAlias)
		h.Provider = RedactText(h.Provider)
		// Imported or SDK headers may contain credentials anywhere in a URL,
		// including its path. Redacted exports do not need the endpoint.
		h.BaseURL = ""
		h.Connection = RedactText(h.Connection)
		h.Protocol = RedactText(h.Protocol)
		h.Cwd = RedactText(h.Cwd)
		if h.Title != "" {
			h.Title = RedactText(h.Title)
		}
		if h.SystemPrompt != "" {
			h.SystemPrompt = RedactText(h.SystemPrompt)
		}
		for i := range es {
			redactEntry(&es[i])
		}
	}
	leafID := activeLeaf(h, es)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(Transcript{
		Header:  h,
		Entries: es,
		LeafID:  leafID,
	})
}

func redactEntry(e *Entry) {
	if e.Message != nil {
		e.Message.ToolName = RedactText(e.Message.ToolName)
		for i := range e.Message.Content {
			e.Message.Content[i].Name = RedactText(e.Message.Content[i].Name)
			if e.Message.Content[i].Text != "" {
				e.Message.Content[i].Text = RedactText(e.Message.Content[i].Text)
			}
			if e.Message.Content[i].Thinking != "" {
				e.Message.Content[i].Thinking = RedactText(e.Message.Content[i].Thinking)
			}
			if len(e.Message.Content[i].Arguments) > 0 {
				e.Message.Content[i].Arguments = redactRawJSON(e.Message.Content[i].Arguments)
			}
		}
		if len(e.Message.Details) > 0 {
			e.Message.Details = redactRawJSON(e.Message.Details)
		}
		if e.Message.ErrorMessage != "" {
			e.Message.ErrorMessage = RedactText(e.Message.ErrorMessage)
		}
	}
	if e.Compaction != nil {
		e.Compaction.Summary = RedactText(e.Compaction.Summary)
		if len(e.Compaction.Details) > 0 {
			e.Compaction.Details = redactRawJSON(e.Compaction.Details)
		}
	}
	if e.BranchSummary != nil {
		e.BranchSummary.Summary = RedactText(e.BranchSummary.Summary)
		if len(e.BranchSummary.Details) > 0 {
			e.BranchSummary.Details = redactRawJSON(e.BranchSummary.Details)
		}
	}
	if e.Usage != nil && len(e.Usage.Metadata) > 0 {
		e.Usage.Metadata = redactRawJSON(e.Usage.Metadata)
	}
	if e.ContextEdit != nil && len(e.ContextEdit.Payload) > 0 {
		e.ContextEdit.Payload = redactRawJSON(e.ContextEdit.Payload)
	}
	if e.Custom != nil && len(e.Custom.Data) > 0 {
		e.Custom.Data = redactRawJSON(e.Custom.Data)
	}
}

func redactRawJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		b, err := json.Marshal(RedactText(string(raw)))
		if err != nil {
			return raw
		}
		return b
	}
	redacted := redactJSONValue(v)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(redacted); err != nil {
		return raw
	}
	return json.RawMessage(bytes.TrimSpace(buf.Bytes()))
}

func redactJSONValue(v any) any {
	switch val := v.(type) {
	case string:
		return RedactText(val)
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = redactJSONValue(elem)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, elem := range val {
			if sensitiveKey.MatchString(k) {
				out[RedactText(k)] = redactPlaceholder
				continue
			}
			out[RedactText(k)] = redactJSONValue(elem)
		}
		return out
	default:
		return v
	}
}

// WriteHTML writes a self-contained offline HTML transcript with inline CSS,
// no <script> tags, and no external network resources.
func WriteHTML(w io.Writer, header Header, entries []Entry, opts ExportOptions) error {
	redact := func(s string) string {
		if opts.Redact {
			return RedactText(s)
		}
		return s
	}

	var b strings.Builder
	b.WriteString(htmlHead(header, opts.IncludeSystemPrompt, redact))
	for _, e := range entries {
		b.WriteString(renderEntryHTML(e, opts.Redact, redact))
	}
	b.WriteString(htmlFoot())
	_, err := io.WriteString(w, b.String())
	return err
}

func htmlHead(header Header, includeSys bool, redact func(string) string) string {
	title := redact(header.ID)
	if header.Title != "" {
		title = redact(header.Title)
	}
	if title == "" {
		title = "session"
	}
	meta := []string{}
	if header.Model != "" {
		meta = append(meta, "model: "+html.EscapeString(redact(header.Model)))
	}
	if header.Provider != "" {
		meta = append(meta, "provider: "+html.EscapeString(redact(header.Provider)))
	}
	if !header.UpdatedAt.IsZero() {
		meta = append(meta, "updated: "+html.EscapeString(header.UpdatedAt.Format(time.RFC3339)))
	}
	var sysBlock string
	if includeSys && header.SystemPrompt != "" {
		sysBlock = msgBlock("meta-block", "System Prompt", html.EscapeString(redact(header.SystemPrompt)), "")
	}
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>sparrow session — %s</title>
<style>
* { margin: 0; padding: 0; box-sizing: border-box; }
body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', sans-serif; background: #FAF9F6; color: #1a1a1a; padding: 2rem 1.5rem; line-height: 1.6; }
.container { max-width: 820px; margin: 0 auto; }
h1 { font-size: 1.25rem; font-weight: 700; margin-bottom: 0.25rem; }
.meta { color: #8B8680; font-size: 0.8rem; margin-bottom: 1.5rem; }
.msg { border-radius: 8px; padding: 0.75rem 1rem; margin-bottom: 0.75rem; border: 1px solid #E8E4DE; background: #fff; }
.role { font-size: 0.7rem; font-weight: 600; text-transform: uppercase; letter-spacing: 0.05em; margin-bottom: 0.4rem; }
.msg.user { background: #F0F4F8; border-color: #4A6FA5; }
.msg.user .role { color: #4A6FA5; }
.msg.assistant { background: #F5F8F6; border-color: #5B8A72; }
.msg.assistant .role { color: #5B8A72; }
.msg.tool { background: #FDF8F0; border-color: #D4A843; }
.msg.tool .role { color: #B8860B; }
.msg.compaction { background: #FFF5F0; border-color: #D97757; }
.msg.compaction .role { color: #D97757; }
.msg.meta-block { background: #F7F7F5; border-color: #D5D2CC; }
.msg.meta-block .role { color: #6E6A64; }
.text { white-space: pre-wrap; word-break: break-word; font-size: 0.875rem; }
.toolcall { margin-top: 0.5rem; padding: 0.5rem 0.75rem; background: #F0EEE9; border-radius: 6px; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 0.78rem; white-space: pre-wrap; word-break: break-word; }
.toolcall .tname { font-weight: 600; color: #B8860B; }
.footer { text-align: center; margin-top: 2rem; color: #B0AAA4; font-size: 0.7rem; }
</style>
</head>
<body>
<div class="container">
<h1>sparrow session — %s</h1>
<p class="meta">%s</p>
%s`, html.EscapeString(title), html.EscapeString(title), strings.Join(meta, " · "), sysBlock)
}

func htmlFoot() string {
	return `<p class="footer">Exported by sparrow</p>
</div>
</body>
</html>
`
}

func renderEntryHTML(e Entry, doRedact bool, redact func(string) string) string {
	switch e.Type {
	case EntryTypeMessage:
		if e.Message == nil {
			return ""
		}
		switch e.Message.Role {
		case RoleUser:
			return msgBlock("user", "User", html.EscapeString(redact(e.Message.Text())), "")
		case RoleAssistant:
			var tools strings.Builder
			for _, c := range e.Message.ToolCalls() {
				args := formatRawPayload(c.Arguments, doRedact, redact)
				tools.WriteString(fmt.Sprintf(`<div class="toolcall"><span class="tname">→ %s</span> %s</div>`,
					html.EscapeString(redact(c.Name)), html.EscapeString(args)))
			}
			return msgBlock("assistant", "Assistant", html.EscapeString(redact(e.Message.Text())), tools.String())
		case RoleToolResult:
			label := "Tool Result"
			if e.Message.ToolName != "" {
				label = "Tool Result: " + e.Message.ToolName
			}
			return msgBlock("tool", html.EscapeString(redact(label)), html.EscapeString(redact(e.Message.Text())), "")
		default:
			return msgBlock("assistant", html.EscapeString(string(e.Message.Role)), "", "")
		}
	case EntryTypeCompaction:
		if e.Compaction == nil {
			return ""
		}
		return msgBlock("compaction", "Compaction", html.EscapeString(redact(e.Compaction.Summary)), "")
	case EntryTypeBranchSummary:
		if e.BranchSummary == nil {
			return ""
		}
		return msgBlock("compaction", "Branch Summary", html.EscapeString(redact(e.BranchSummary.Summary)), "")
	case EntryTypeModelChange:
		if e.ModelChange == nil {
			return ""
		}
		model := e.ModelChange.Model
		if e.ModelChange.Provider != "" {
			model = e.ModelChange.Provider + "/" + model
		}
		return msgBlock("meta-block", "Model Change", html.EscapeString(redact(model)), "")
	case EntryTypeThinkingLevelChange:
		if e.ThinkingLevelChange == nil {
			return ""
		}
		return msgBlock("meta-block", "Thinking Level Change", html.EscapeString(redact(e.ThinkingLevelChange.Level)), "")
	case EntryTypeUsage:
		if e.Usage == nil {
			return ""
		}
		return msgBlock("meta-block", "Usage", html.EscapeString(formatUsageText(e.Usage, doRedact, redact)), "")
	case EntryTypeContextEdit:
		if e.ContextEdit == nil {
			return ""
		}
		return msgBlock("meta-block", "Context Edit", html.EscapeString(formatContextEditText(e.ContextEdit, doRedact, redact)), "")
	case EntryTypeCustom:
		if e.Custom == nil {
			return ""
		}
		return msgBlock("meta-block", "Custom", html.EscapeString(formatCustomText(e.Custom, doRedact, redact)), "")
	default:
		return ""
	}
}

func formatRawPayload(raw json.RawMessage, doRedact bool, redact func(string) string) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	if doRedact {
		return string(redactRawJSON(trimmed))
	}
	return redact(string(trimmed))
}

func formatUsageText(u *UsageEntryData, doRedact bool, redact func(string) string) string {
	var lines []string
	if u.Source != "" {
		lines = append(lines, "source: "+redact(u.Source))
	}
	if u.Provider != "" || u.Model != "" {
		model := u.Model
		if u.Provider != "" && model != "" {
			model = u.Provider + "/" + model
		} else if u.Provider != "" {
			model = u.Provider
		}
		lines = append(lines, "model: "+redact(model))
	}
	tokParts := []string{
		fmt.Sprintf("%d in", u.InputTokens),
		fmt.Sprintf("%d out", u.OutputTokens),
	}
	if u.CacheReadTokens > 0 {
		tokParts = append(tokParts, fmt.Sprintf("%d cache_read", u.CacheReadTokens))
	}
	if u.CacheWriteTokens > 0 {
		tokParts = append(tokParts, fmt.Sprintf("%d cache_write", u.CacheWriteTokens))
	}
	if u.EstimatedCostUSD > 0 {
		tokParts = append(tokParts, "$"+strconv.FormatFloat(u.EstimatedCostUSD, 'f', -1, 64))
	}
	lines = append(lines, "tokens: "+strings.Join(tokParts, ", "))
	if meta := formatRawPayload(u.Metadata, doRedact, redact); meta != "" {
		lines = append(lines, "metadata: "+meta)
	}
	return strings.Join(lines, "\n")
}

func formatContextEditText(ce *ContextEditData, doRedact bool, redact func(string) string) string {
	var lines []string
	if ce.Op != "" {
		lines = append(lines, "op: "+redact(ce.Op))
	}
	if ce.TargetEntryID != "" {
		lines = append(lines, "target: "+redact(ce.TargetEntryID))
	}
	if payload := formatRawPayload(ce.Payload, doRedact, redact); payload != "" {
		lines = append(lines, "payload: "+payload)
	}
	return strings.Join(lines, "\n")
}

func formatCustomText(c *CustomData, doRedact bool, redact func(string) string) string {
	var lines []string
	if c.CustomType != "" {
		lines = append(lines, "type: "+redact(c.CustomType))
	}
	if data := formatRawPayload(c.Data, doRedact, redact); data != "" {
		lines = append(lines, "data: "+data)
	}
	return strings.Join(lines, "\n")
}

func msgBlock(class, label, escapedText, extra string) string {
	var b strings.Builder
	b.WriteString(`<div class="msg `)
	b.WriteString(class)
	b.WriteString(`"><div class="role">`)
	b.WriteString(label)
	b.WriteString(`</div>`)
	if escapedText != "" {
		b.WriteString(`<div class="text">`)
		b.WriteString(escapedText)
		b.WriteString(`</div>`)
	}
	b.WriteString(extra)
	b.WriteString("</div>\n")
	return b.String()
}
