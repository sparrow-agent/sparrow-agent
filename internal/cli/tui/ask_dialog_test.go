package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
)

func TestAskDialogSelectsOptionAndFreeText(t *testing.T) {
	req := plugin.AskRequest{Header: "Mode", Question: "Which one?", Options: []plugin.AskOption{{Label: "alpha", Description: "first"}, {Label: "beta"}}}
	reply := make(chan plugin.AskResponse, 1)
	m := NewModel(Options{Theme: "dark"})
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m.ask.open(req, reply)

	next, _ := m.handleKey(keyPress("down"))
	m = next.(Model)
	next, _ = m.handleKey(keyPress("enter"))
	m = next.(Model)
	if m.ask.active {
		t.Fatal("dialog should close after confirm")
	}
	if got := <-reply; got.Answer != "beta" || got.Cancelled {
		t.Fatalf("answer = %+v, want beta", got)
	}

	reply2 := make(chan plugin.AskResponse, 1)
	m.ask.open(req, reply2)
	for _, ch := range "own" {
		next, _ = m.handleKey(tea.KeyPressMsg{Code: ch, Text: string(ch)})
		m = next.(Model)
	}
	next, _ = m.handleKey(keyPress("enter"))
	m = next.(Model)
	if got := <-reply2; got.Answer != "own" {
		t.Fatalf("typed answer = %+v, want own", got)
	}

	reply3 := make(chan plugin.AskResponse, 1)
	m.ask.open(req, reply3)
	next, _ = m.handleKey(keyPress("esc"))
	m = next.(Model)
	if got := <-reply3; !got.Cancelled || got.Answer != "" {
		t.Fatalf("cancel answer = %+v, want cancelled", got)
	}
}

func TestPluginAskMsgOpensDialogThroughUpdate(t *testing.T) {
	req := plugin.AskRequest{Question: "Continue?", Options: []plugin.AskOption{{Label: "yes"}, {Label: "no"}}}
	reply := make(chan plugin.AskResponse, 1)
	m := NewModel(Options{Theme: "dark"})
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	next, _ := m.Update(pluginAskMsg{req: req, reply: reply})
	m = next.(Model)
	if !m.ask.active || !m.hasModalPicker() && !m.inlineModalActive() {
		t.Fatal("pluginAskMsg should open the modal")
	}
	if !strings.Contains(stripANSI(m.renderContent()), "Continue?") {
		t.Fatal("modal view missing question")
	}
	next, _ = m.Update(keyPress("enter"))
	m = next.(Model)
	if m.ask.active {
		t.Fatal("dialog should close after confirm")
	}
	if got := <-reply; got.Answer != "yes" {
		t.Fatalf("answer = %+v, want yes", got)
	}
}

func TestAskDialogMultiSelectAndRender(t *testing.T) {
	req := plugin.AskRequest{
		Question:    "Pick any",
		MultiSelect: true,
		Options:     []plugin.AskOption{{Label: "one"}, {Label: "two"}},
	}
	reply := make(chan plugin.AskResponse, 1)
	m := NewModel(Options{Theme: "dark"})
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m.ask.open(req, reply)
	view := stripANSI(m.renderContent())
	if !strings.Contains(view, "Pick any") || !strings.Contains(view, "Space toggle") {
		t.Fatalf("dialog view missing question/hint:\n%s", view)
	}
	next, _ := m.handleKey(tea.KeyPressMsg{Code: ' ', Text: " "})
	m = next.(Model)
	next, _ = m.handleKey(keyPress("down"))
	m = next.(Model)
	next, _ = m.handleKey(tea.KeyPressMsg{Code: ' ', Text: " "})
	m = next.(Model)
	next, _ = m.handleKey(keyPress("enter"))
	m = next.(Model)
	if got := <-reply; got.Answer != "one, two" {
		t.Fatalf("multi answer = %+v, want one, two", got)
	}
}

func TestTUIAskerCancelsWhenContextDone(t *testing.T) {
	ch := make(chan tea.Msg, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	asker := tuiAsker(ctx, ch)
	got, err := asker(context.Background(), plugin.AskRequest{Question: "q"})
	if err != nil || !got.Cancelled {
		t.Fatalf("got %+v, %v; want cancelled", got, err)
	}
}

func TestAskDialogWrapsLongAndMultilineText(t *testing.T) {
	long := strings.Repeat("界", 60)
	req := plugin.AskRequest{
		Question: "第一行问题\n" + long,
		Options:  []plugin.AskOption{{Label: "alpha", Description: long}},
	}
	reply := make(chan plugin.AskResponse, 1)
	m := NewModel(Options{Theme: "dark"})
	m = apply(t, m, tea.WindowSizeMsg{Width: 40, Height: 60})
	m.ask.open(req, reply)
	view := stripANSI(m.renderContent())
	if !strings.Contains(view, "Your answer:") || !strings.Contains(view, "Enter confirm") {
		t.Fatalf("answer prompt or hint pushed off-screen:\n%s", view)
	}
	joined := strings.ReplaceAll(view, "\n", "")
	joined = strings.ReplaceAll(joined, " ", "")
	if !strings.Contains(joined, "第一行问题") || strings.Count(joined, long) != 2 {
		t.Fatalf("wrapped view lost text content (long=%d):\n%s", strings.Count(joined, long), view)
	}
}

func TestAskUserSequentialMultiQuestionAndAllowOtherAndMouseAndCancel(t *testing.T) {
	// 1. Sequential multi-question handler: Q1 (!allow_other -> selected), Q2 (allow_other -> other_text).
	ch := make(chan tea.Msg, 2)
	handler := tuiAskUserHandler(context.Background(), ch)
	respCh := make(chan agenttool.UserInputResponse, 1)
	go func() {
		r, err := handler(context.Background(), agenttool.UserInputRequest{
			RequestID:  "uiq-1",
			ToolCallID: "tc-1",
			Questions: []agenttool.UserInputQuestion{
				{ID: "db", Question: "Which DB?", Options: []agenttool.UserInputOption{{Label: "Postgres"}, {Label: "SQLite"}}, AllowOther: false},
				{ID: "auth", Question: "Which Auth?", Options: []agenttool.UserInputOption{{Label: "JWT"}, {Label: "Session"}}, AllowOther: true},
			},
		})
		if err != nil {
			t.Errorf("handler err: %v", err)
		}
		respCh <- r
	}()

	m := NewModel(Options{Theme: "dark"})
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m.input.Blur()

	// Q1 arrives (!allow_other): typing/paste must be ignored; digit '2' selects SQLite.
	msg1 := (<-ch).(pluginAskMsg)
	if msg1.title != "Question 1/2" || msg1.allowFreeText {
		t.Fatalf("unexpected Q1 msg: title=%q allowFreeText=%v", msg1.title, msg1.allowFreeText)
	}
	next, _ := m.Update(msg1)
	m = next.(Model)
	if strings.Contains(stripANSI(m.renderContent()), "Your answer:") {
		t.Fatal("!allow_other dialog must omit free-text prompt")
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	m = next.(Model)
	next, _ = m.Update(tea.PasteMsg{Content: "ignored"})
	m = next.(Model)
	if len(m.ask.text) != 0 {
		t.Fatalf("!allow_other dialog accepted free text: %q", string(m.ask.text))
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: '2', Text: "2"})
	m = next.(Model)
	if m.ask.active || !m.input.Focused() {
		t.Fatalf("Q1 confirm should close dialog and restore composer focus: active=%v focused=%v", m.ask.active, m.input.Focused())
	}

	// Q2 arrives (allow_other): free text becomes OtherText.
	msg2 := (<-ch).(pluginAskMsg)
	if msg2.title != "Question 2/2" || !msg2.allowFreeText {
		t.Fatalf("unexpected Q2 msg: title=%q allowFreeText=%v", msg2.title, msg2.allowFreeText)
	}
	next, _ = m.Update(msg2)
	m = next.(Model)
	for _, r := range "mTLS" {
		next, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		m = next.(Model)
	}
	next, _ = m.Update(keyPress("enter"))
	m = next.(Model)

	resp := <-respCh
	if resp.Cancelled || len(resp.Answers) != 2 {
		t.Fatalf("unexpected resp: %+v", resp)
	}
	if resp.Answers[0].ID != "db" || resp.Answers[0].Selected != "SQLite" || resp.Answers[0].OtherText != "" {
		t.Fatalf("Q1 answer mismatch: %+v", resp.Answers[0])
	}
	if resp.Answers[1].ID != "auth" || resp.Answers[1].OtherText != "mTLS" || resp.Answers[1].Selected != "" {
		t.Fatalf("Q2 answer mismatch: %+v", resp.Answers[1])
	}

	// 2. Mouse left-click selects and confirms clicked option row, restoring composer focus.
	replyClick := make(chan askUserQuestionReply, 1)
	m.input.Blur()
	clickMsg := pluginAskMsg{
		req:           plugin.AskRequest{Question: "Click one", Options: []plugin.AskOption{{Label: "first"}, {Label: "second"}}},
		allowFreeText: false,
		title:         "Question",
		structured:    replyClick,
	}
	next, _ = m.Update(clickMsg)
	m = next.(Model)
	_, rows := m.ask.layout(m.theme, m.width)
	if len(rows) != 2 {
		t.Fatalf("expected 2 option row ranges, got %d", len(rows))
	}
	next, _ = m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: 4, Y: rows[1].startY})
	m = next.(Model)
	if got := <-replyClick; got.cancelled || got.selected != "second" {
		t.Fatalf("mouse click reply = %+v, want selected=second", got)
	}
	if !m.input.Focused() {
		t.Fatal("mouse click confirm must restore composer focus")
	}

	// 3. runEndMsg cancels active ask_user dialog and clears AskUserTool handler.
	askTool := &agenttool.AskUserTool{}
	askTool.SetHandler(handler)
	m.session = &runSession{agentCtx: &agentcore.AgentContext{Tools: []agentcore.AgentTool{askTool}}}
	replyEnd := make(chan askUserQuestionReply, 1)
	next, _ = m.Update(pluginAskMsg{
		req:        plugin.AskRequest{Question: "Interrupted?"},
		structured: replyEnd,
	})
	m = next.(Model)
	next, _ = m.Update(runEndMsg{})
	m = next.(Model)
	if got := <-replyEnd; !got.cancelled {
		t.Fatalf("runEndMsg must cancel active dialog, got %+v", got)
	}
	if askTool.Handler() != nil {
		t.Fatal("runEndMsg must clear AskUserTool handler")
	}
}

func TestAskUserTimeoutClosesModalAndAllowsNextPrompt(t *testing.T) {
	ch := make(chan tea.Msg, 4)
	handler := tuiAskUserHandler(context.Background(), ch)
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan agenttool.UserInputResponse, 1)
	go func() {
		r, _ := handler(ctx, agenttool.UserInputRequest{
			RequestID:  "uiq-timeout",
			ToolCallID: "tc-timeout",
			Questions: []agenttool.UserInputQuestion{
				{ID: "q1", Question: "Will timeout?", Options: []agenttool.UserInputOption{{Label: "yes"}, {Label: "no"}}},
			},
		})
		done <- r
	}()

	m := NewModel(Options{Theme: "dark"})
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m.input.Blur()

	openMsg := (<-ch).(pluginAskMsg)
	next, _ := m.Update(openMsg)
	m = next.(Model)
	if !m.ask.active {
		t.Fatal("expected ask modal open")
	}

	// Timeout/cancel while modal is open must emit pluginAskCancelMsg and close the dialog.
	cancel()
	res := <-done
	if !res.Cancelled {
		t.Fatalf("expected cancelled response, got %+v", res)
	}
	cancelMsg := (<-ch).(pluginAskCancelMsg)
	next, _ = m.Update(cancelMsg)
	m = next.(Model)
	if m.ask.active || !m.input.Focused() {
		t.Fatalf("pluginAskCancelMsg must close modal and restore composer focus: active=%v focused=%v", m.ask.active, m.input.Focused())
	}

	// Subsequent ask_user prompt opens cleanly without being rejected as concurrent.
	reply2 := make(chan askUserQuestionReply, 1)
	next, _ = m.Update(pluginAskMsg{
		req:        plugin.AskRequest{Question: "Second question", Options: []plugin.AskOption{{Label: "a"}, {Label: "b"}}},
		structured: reply2,
	})
	m = next.(Model)
	if !m.ask.active {
		t.Fatal("next ask_user modal should open cleanly after timeout cancel")
	}

	// Already-cancelled pluginAskMsg must not open the modal.
	staleReply := make(chan askUserQuestionReply, 1)
	next, _ = m.Update(keyPress("esc"))
	m = next.(Model)
	next, _ = m.Update(pluginAskMsg{
		ctx:        ctx,
		req:        plugin.AskRequest{Question: "Stale question", Options: []plugin.AskOption{{Label: "a"}, {Label: "b"}}},
		structured: staleReply,
	})
	m = next.(Model)
	if m.ask.active {
		t.Fatal("already-cancelled pluginAskMsg must not open modal")
	}
	if got := <-staleReply; !got.cancelled {
		t.Fatalf("stale pluginAskMsg should reply cancelled, got %+v", got)
	}
}
