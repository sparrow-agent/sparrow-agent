package compaction

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

func TestExtractFileOpsAndLists(t *testing.T) {
	readArgs, _ := json.Marshal(map[string]string{"path": "a.go"})
	writeArgs, _ := json.Marshal(map[string]string{"path": "b.go"})
	editArgs, _ := json.Marshal(map[string]string{"path": "a.go"}) // a.go also edited -> modified wins
	msgs := []agentcore.Message{
		assistantToolCall("1", "read"),
		assistantToolCall("2", "write"),
		assistantToolCall("3", "edit"),
	}
	// Attach args by rebuilding with arguments.
	msgs[0] = agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("1", "read", readArgs)}}
	msgs[1] = agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("2", "write", writeArgs)}}
	msgs[2] = agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("3", "edit", editArgs)}}

	ops := NewFileOps()
	for _, m := range msgs {
		extractFileOpsFromMessage(m, ops)
	}
	read, modified := computeFileLists(ops)
	// a.go was read AND edited -> only in modified; b.go written -> modified.
	if len(read) != 0 {
		t.Fatalf("readFiles: got %v, want []", read)
	}
	if strings.Join(modified, ",") != "a.go,b.go" {
		t.Fatalf("modifiedFiles: got %v, want [a.go b.go]", modified)
	}
}

func TestFormatFileOperations(t *testing.T) {
	if got := formatFileOperations(nil, nil); got != "" {
		t.Fatalf("empty: got %q, want empty", got)
	}
	got := formatFileOperations([]string{"r.go"}, []string{"m.go"})
	if !strings.Contains(got, "<read-files>\nr.go\n</read-files>") {
		t.Fatalf("missing read-files block: %q", got)
	}
	if !strings.Contains(got, "<modified-files>\nm.go\n</modified-files>") {
		t.Fatalf("missing modified-files block: %q", got)
	}
}

func TestSerializeConversation(t *testing.T) {
	args, _ := json.Marshal(map[string]any{"path": "x.go", "n": 1})
	msgs := []agentcore.Message{
		userMsg("hello"),
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content: agentcore.ContentList{
				agentcore.NewThinkingContent("thinking hard"),
				agentcore.NewTextContent("here goes"),
				agentcore.NewToolCallContent("t1", "read", args),
			},
		},
		toolResult("t1"),
	}
	got := serializeConversation(msgs)
	for _, want := range []string{
		"[User]: hello",
		"[Assistant thinking]: thinking hard",
		"[Assistant]: here goes",
		"[Assistant tool calls]: read(",
		"[Tool result]: result",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("serialize missing %q in:\n%s", want, got)
		}
	}
}

func TestTruncateForSummary(t *testing.T) {
	if got := truncateForSummary("short", 100); got != "short" {
		t.Fatalf("no truncation expected: %q", got)
	}
	long := strings.Repeat("z", 2500)
	got := truncateForSummary(long, toolResultMaxChars)
	if !strings.Contains(got, "more characters truncated") {
		t.Fatalf("expected truncation marker: %q", got[len(got)-60:])
	}
}

// fakeStreamFn returns a StreamFn that yields a single done event with the
// given assistant message, capturing the LlmContext it was called with.
func fakeStreamFn(final agentcore.AssistantMessage, capture *provider.LlmContext) provider.StreamFn {
	return func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		if capture != nil {
			*capture = llm
		}
		s := provider.NewAssistantMessageEventStream(4)
		go func() {
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
			s.SetResult(final)
			s.Close()
		}()
		return s, nil
	}
}

func assistantText(text string) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
		StopReason: agentcore.StopReasonEndTurn,
	}
}

func TestGenerateSummaryFirstTime(t *testing.T) {
	var captured provider.LlmContext
	stream := fakeStreamFn(assistantText("## Goal\ndo the thing"), &captured)
	model := provider.Model{ID: "m", MaxOutputTokens: 8000}
	msgs := []agentcore.Message{userMsg("please do X")}

	got, err := GenerateSummary(context.Background(), stream, model, msgs, 16384, "", provider.StreamConfig{})
	if err != nil {
		t.Fatalf("GenerateSummary: %v", err)
	}
	if !strings.Contains(got, "## Goal") {
		t.Fatalf("summary text: %q", got)
	}
	// System prompt must be the summarization system prompt.
	if captured.SystemPrompt != SUMMARIZATION_SYSTEM_PROMPT {
		t.Fatalf("system prompt mismatch")
	}
	// First-time prompt uses the non-update template and wraps the conversation.
	promptText := textOf(captured.Messages[0].(agentcore.UserMessage).Content)
	if !strings.Contains(promptText, "<conversation>") || strings.Contains(promptText, "<previous-summary>") {
		t.Fatalf("first-time prompt shape wrong:\n%s", promptText)
	}
	if !strings.Contains(promptText, "Create a structured context checkpoint") {
		t.Fatalf("expected first-time template")
	}
}

func TestGenerateSummaryUpdateUsesPrevious(t *testing.T) {
	var captured provider.LlmContext
	stream := fakeStreamFn(assistantText("updated summary"), &captured)
	model := provider.Model{ID: "m"}
	msgs := []agentcore.Message{userMsg("more work")}

	_, err := GenerateSummary(context.Background(), stream, model, msgs, 16384, "PRIOR SUMMARY", provider.StreamConfig{})
	if err != nil {
		t.Fatalf("GenerateSummary: %v", err)
	}
	promptText := textOf(captured.Messages[0].(agentcore.UserMessage).Content)
	if !strings.Contains(promptText, "<previous-summary>\nPRIOR SUMMARY") {
		t.Fatalf("update prompt should embed previous summary:\n%s", promptText)
	}
	if !strings.Contains(promptText, "NEW conversation messages to incorporate") {
		t.Fatalf("expected update template")
	}
}

func TestGenerateSummaryMaxTokensCap(t *testing.T) {
	var gotMax int
	stream := func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		if v, ok := cfg.Extra["max_tokens"].(int); ok {
			gotMax = v
		}
		s := provider.NewAssistantMessageEventStream(2)
		go func() {
			m := assistantText("ok")
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: m})
			s.SetResult(m)
			s.Close()
		}()
		return s, nil
	}
	// 0.8 * 16384 = 13107, but model max output is 5000 -> cap at 5000.
	model := provider.Model{ID: "m", MaxOutputTokens: 5000}
	_, err := GenerateSummary(context.Background(), stream, model, []agentcore.Message{userMsg("x")}, 16384, "", provider.StreamConfig{})
	if err != nil {
		t.Fatalf("GenerateSummary: %v", err)
	}
	if gotMax != 5000 {
		t.Fatalf("max_tokens: got %d, want 5000", gotMax)
	}
}

func TestGenerateSummaryErrorStopReason(t *testing.T) {
	errMsg := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonError, ErrorMessage: "boom"}
	stream := fakeStreamFn(errMsg, nil)
	_, err := GenerateSummary(context.Background(), stream, provider.Model{ID: "m"}, []agentcore.Message{userMsg("x")}, 16384, "", provider.StreamConfig{})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected error containing 'boom', got %v", err)
	}
}

func TestCompactRebuildsContext(t *testing.T) {
	readArgs, _ := json.Marshal(map[string]string{"path": "old.go"})
	msgs := []agentcore.Message{
		userMsg("turn one"), // 0
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("t1", "read", readArgs)}}, // 1
		toolResult("t1"),                // 2
		bigUser(100),                    // 3
		assistantMsg("recent", nil, ""), // 4
	}
	stream := fakeStreamFn(assistantText("## Goal\nx"), nil)
	// Small keepRecentTokens so the cut lands on the recent bigUser(100) turn,
	// leaving the earlier read/toolResult prefix to be summarized.
	settings := CompactionSettings{Enabled: true, ReserveTokens: 16384, KeepRecentTokens: 50}
	res, err := Compact(context.Background(), stream, provider.Model{ID: "m"}, msgs, settings, -1, nil, "", provider.StreamConfig{})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if res == nil {
		t.Fatal("Compact returned nil result")
	}
	// old.go was read in the summarized prefix.
	if strings.Join(res.Details.ReadFiles, ",") != "old.go" {
		t.Fatalf("readFiles: got %v, want [old.go]", res.Details.ReadFiles)
	}
	if !strings.Contains(res.Summary, "<read-files>") {
		t.Fatalf("summary should carry file metadata: %q", res.Summary)
	}
	rebuilt := res.RebuildContext(msgs, 123)
	if rebuilt[0].Role() != agentcore.RoleCompaction {
		t.Fatalf("first rebuilt message must be compaction, got %s", rebuilt[0].Role())
	}
	// Retained tail begins at FirstKeptIndex.
	if len(rebuilt) != 1+(len(msgs)-res.FirstKeptIndex) {
		t.Fatalf("rebuilt length: got %d", len(rebuilt))
	}
}

func TestCompactNothingToSummarize(t *testing.T) {
	// prevCompactionIndex already at/after the cut -> nil result.
	msgs := []agentcore.Message{userMsg("a"), assistantMsg("b", nil, "")}
	stream := fakeStreamFn(assistantText("unused"), nil)
	res, err := Compact(context.Background(), stream, provider.Model{ID: "m"}, msgs, DefaultCompactionSettings, 5, nil, "", provider.StreamConfig{})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if res != nil {
		t.Fatalf("expected nil result when nothing to summarize, got %+v", res)
	}
}

func TestCompactionMessageRoundTrip(t *testing.T) {
	details, _ := json.Marshal(CompactionDetails{ReadFiles: []string{"a"}, ModifiedFiles: []string{"b"}})
	cm := agentcore.CompactionMessage{
		RoleField:    agentcore.RoleCompaction,
		Summary:      "the summary",
		TokensBefore: 42,
		Details:      details,
		Timestamp:    7,
	}
	list := agentcore.MessageList{cm}
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back agentcore.MessageList
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(back) != 1 || back[0].Role() != agentcore.RoleCompaction {
		t.Fatalf("round-trip role: %+v", back)
	}
	got := back[0].(agentcore.CompactionMessage)
	if got.Summary != "the summary" || got.TokensBefore != 42 {
		t.Fatalf("round-trip fields: %+v", got)
	}
}

func TestFindPreviousCompactionAndSerializeConversation(t *testing.T) {
	details, _ := json.Marshal(CompactionDetails{
		ReadFiles:     []string{"read.go"},
		ModifiedFiles: []string{"mod.go"},
	})
	cm := agentcore.CompactionMessage{
		RoleField:    agentcore.RoleCompaction,
		Summary:      "PRIOR_COMPACT_SUMMARY",
		TokensBefore: 1200,
		Details:      details,
	}
	msgs := []agentcore.Message{
		cm,
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("recent follow-up")}},
	}
	idx, prevDetails, prevSummary := FindPreviousCompaction(msgs)
	if idx != 0 {
		t.Fatalf("FindPreviousCompaction idx = %d, want 0", idx)
	}
	if prevSummary != "PRIOR_COMPACT_SUMMARY" {
		t.Fatalf("prevSummary = %q, want PRIOR_COMPACT_SUMMARY", prevSummary)
	}
	if prevDetails == nil || len(prevDetails.ReadFiles) != 1 || prevDetails.ReadFiles[0] != "read.go" || len(prevDetails.ModifiedFiles) != 1 || prevDetails.ModifiedFiles[0] != "mod.go" {
		t.Fatalf("prevDetails = %+v", prevDetails)
	}

	serialized := serializeConversation(msgs)
	if !strings.Contains(serialized, "[Prior compaction summary]: PRIOR_COMPACT_SUMMARY") {
		t.Errorf("serializeConversation missing CompactionMessage summary:\n%s", serialized)
	}
}

func TestIterativeSecondCompactionPreservesPriorDetailsAndSummary(t *testing.T) {
	details, _ := json.Marshal(CompactionDetails{
		ReadFiles:     []string{"legacy_read.go"},
		ModifiedFiles: []string{"legacy_mod.go"},
	})
	big := strings.Repeat("x", 100000) // forces FindCutPoint past index 1 with KeepRecentTokens=20000
	msgs := []agentcore.Message{
		agentcore.CompactionMessage{
			RoleField: agentcore.RoleCompaction,
			Summary:   "FIRST_SUMMARY",
			Details:   details,
		},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("after-compact-1 " + big)}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("reply-1")}},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("latest-2 " + big)}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("reply-2")}},
	}

	var capturedPrompt string
	stream := func(ctx context.Context, modelID string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		if len(llm.Messages) > 0 {
			if um, ok := llm.Messages[0].(agentcore.UserMessage); ok {
				capturedPrompt = textOf(um.Content)
			}
		}
		s := provider.NewAssistantMessageEventStream(1)
		_ = s.Emit(ctx, provider.StreamDoneEvent{
			Message: agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				StopReason: agentcore.StopReasonEndTurn,
				Content:    agentcore.ContentList{agentcore.NewTextContent("SECOND_UPDATED_SUMMARY")},
			},
		})
		s.Close()
		return s, nil
	}

	prevIdx, prevDetails, prevSummary := FindPreviousCompaction(msgs)
	res, err := Compact(context.Background(), stream, provider.Model{Provider: "test", ID: "m"}, msgs, DefaultCompactionSettings, prevIdx, prevDetails, prevSummary, provider.StreamConfig{})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if res == nil {
		t.Fatal("expected non-nil second compaction result")
	}
	if !strings.Contains(capturedPrompt, "<previous-summary>\nFIRST_SUMMARY\n</previous-summary>") {
		t.Errorf("second compaction prompt did not embed <previous-summary>:\n%s", capturedPrompt)
	}
	if !strings.Contains(res.Summary, "legacy_read.go") || !strings.Contains(res.Summary, "legacy_mod.go") {
		t.Errorf("second compaction lost previous file details:\n%s", res.Summary)
	}
}

func TestCachedUsageAfterRebuild(t *testing.T) {
	for api, want := range map[string]int{"anthropic": 1030, "openai": 30} {
		m := assistantMsg("answer", &agentcore.Usage{InputTokens: 20, OutputTokens: 10, CacheReadTokens: 1000}, "end_turn")
		m.API = api
		msgs := agentcore.MessageList{m}
		if got := EstimateContextTokens(msgs).Tokens; got != want {
			t.Errorf("%s got %d want %d", api, got, want)
		}
		rebuilt := (&CompactionResult{Summary: "summary"}).RebuildContext(msgs, 1)
		if EstimateContextTokens(rebuilt).LastUsageIndex != -1 || msgs[0].(agentcore.AssistantMessage).Usage == nil {
			t.Error("stale usage or modified original")
		}
	}
}
func TestSummaryBudget(t *testing.T) {
	raw := strings.Repeat("你", 100000)
	if !utf8.ValidString(truncateForSummary(raw, 5)) {
		t.Error("split UTF-8")
	}
	msg := agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewToolCallContent("1", "read", json.RawMessage(raw))}}
	if got := serializeConversation(agentcore.MessageList{msg}); len(got) > 4096 || !utf8.ValidString(got) {
		t.Errorf("tool args: %d", len(got))
	}
	if got := serializeConversation(agentcore.MessageList{assistantMsg(raw, nil, "end_turn")}); len(got) > 128<<10 || !utf8.ValidString(got) {
		t.Errorf("transcript: %d", len(got))
	}
}

func TestMultilingualSummaryBudget(t *testing.T) {
	var captured provider.LlmContext
	stream := fakeStreamFn(assistantMsg("summary", nil, "end_turn"), &captured)
	text := strings.Repeat("你🙂", 40000)
	_, err := GenerateSummary(t.Context(), stream, provider.Model{ContextWindow: 16384}, agentcore.MessageList{assistantMsg(text, nil, "end_turn"), assistantMsg("latest progress", nil, "end_turn")}, 4096, text, provider.StreamConfig{})
	if err != nil {
		t.Fatal(err)
	}
	prompt := textOf(captured.Messages[0].(agentcore.UserMessage).Content)
	if !strings.Contains(prompt, "latest progress") {
		t.Error("lost latest progress")
	}
	if !utf8.ValidString(prompt) || len(prompt)+len(captured.SystemPrompt) > 16384-4096 {
		t.Errorf("budget exceeded: %d bytes", len(prompt))
	}
}

func TestExtractFileOpsFromBashToolResultDetails(t *testing.T) {
	ops := NewFileOps()
	extractFileOpsFromMessage(agentcore.ToolResultMessage{
		RoleField: agentcore.RoleToolResult,
		ToolName:  "bash",
		Details:   map[string]any{"exitCode": 0, "modified_files": []string{"a.go", "b.go"}},
	}, ops)
	extractFileOpsFromMessage(agentcore.ToolResultMessage{
		RoleField: agentcore.RoleToolResult,
		ToolName:  "bash",
		Details:   map[string]any{"exitCode": 0, "modified_files": []any{"c.go", ""}},
	}, ops)
	_, modified := computeFileLists(ops)
	if len(modified) != 3 || modified[0] != "a.go" || modified[1] != "b.go" || modified[2] != "c.go" {
		t.Fatalf("modified = %v, want [a.go b.go c.go]", modified)
	}
}
