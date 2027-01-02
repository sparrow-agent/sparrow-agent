// This file implements the TUI's plugin question dialog: when a plugin tool
// sends the host a ui/ask request during a run, the run goroutine hands the
// question to the Bubble Tea loop as pluginAskMsg. The dialog renders as a
// full-screen modal (like the theme picker), the next key presses belong to it,
// and confirming or cancelling sends the answer back to the waiting plugin.
package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
)

// pluginAskMsg carries a plugin ui/ask request or a built-in ask_user question
// into the Bubble Tea update loop. reply receives the user's answer (buffered,
// so the sender never blocks after the modal is dismissed or the run ends).
type pluginAskMsg struct {
	ctx           context.Context
	req           plugin.AskRequest
	allowFreeText bool
	title         string
	reply         chan<- plugin.AskResponse
	structured    chan<- askUserQuestionReply
}

type pluginAskCancelMsg struct {
	structured chan<- askUserQuestionReply
}

type askUserQuestionReply struct {
	selected  string
	otherText string
	cancelled bool
}

type optionRowRange struct {
	startY int
	endY   int // exclusive
}

// askDialog is the modal question dialog state.
type askDialog struct {
	active        bool
	req           plugin.AskRequest
	allowFreeText bool
	title         string
	reply         chan<- plugin.AskResponse
	structured    chan<- askUserQuestionReply
	selected      int
	checked       []bool
	text          []rune
	optionRows    []optionRowRange
}

func (d *askDialog) open(req plugin.AskRequest, reply chan<- plugin.AskResponse) {
	d.active = true
	d.req = req
	d.allowFreeText = true
	d.title = "Question"
	d.reply = reply
	d.structured = nil
	d.selected = 0
	d.checked = make([]bool, len(req.Options))
	d.text = nil
	d.optionRows = nil
}

func (d *askDialog) openMsg(msg pluginAskMsg) {
	d.active = true
	d.req = msg.req
	d.allowFreeText = msg.allowFreeText
	if msg.req.MultiSelect && msg.structured == nil {
		d.allowFreeText = true
	}
	if msg.title != "" {
		d.title = msg.title
	} else {
		d.title = "Question"
	}
	d.reply = msg.reply
	d.structured = msg.structured
	d.selected = 0
	d.checked = make([]bool, len(msg.req.Options))
	d.text = nil
	d.optionRows = nil
}

func (d *askDialog) finish(resp plugin.AskResponse) {
	if d.reply != nil {
		select {
		case d.reply <- resp:
		default:
		}
	}
	if d.structured != nil {
		select {
		case d.structured <- askUserQuestionReply{cancelled: resp.Cancelled}:
		default:
		}
	}
	d.reset()
}

func (d *askDialog) finishStructured(r askUserQuestionReply) {
	if d.structured != nil {
		select {
		case d.structured <- r:
		default:
		}
	}
	if d.reply != nil {
		ans := r.selected
		if r.otherText != "" {
			ans = r.otherText
		}
		select {
		case d.reply <- plugin.AskResponse{Answer: ans, Cancelled: r.cancelled}:
		default:
		}
	}
	d.reset()
}

func (d *askDialog) reset() {
	d.active = false
	d.req = plugin.AskRequest{}
	d.allowFreeText = false
	d.title = ""
	d.reply = nil
	d.structured = nil
	d.checked = nil
	d.text = nil
	d.optionRows = nil
}

func (d *askDialog) submit() {
	if d.allowFreeText {
		if typed := strings.TrimSpace(string(d.text)); typed != "" {
			if d.structured != nil {
				d.finishStructured(askUserQuestionReply{otherText: typed})
			} else {
				d.finish(plugin.AskResponse{Answer: typed})
			}
			return
		}
	}
	if len(d.req.Options) > 0 {
		if d.req.MultiSelect {
			var picked []string
			for i, ok := range d.checked {
				if ok {
					picked = append(picked, d.req.Options[i].Label)
				}
			}
			if len(picked) > 0 {
				d.finish(plugin.AskResponse{Answer: strings.Join(picked, ", ")})
				return
			}
		}
		if d.selected >= 0 && d.selected < len(d.req.Options) {
			label := d.req.Options[d.selected].Label
			if d.structured != nil {
				d.finishStructured(askUserQuestionReply{selected: label})
			} else {
				d.finish(plugin.AskResponse{Answer: label})
			}
			return
		}
	}
}

func (d *askDialog) handleMouseClick(theme Theme, width, y int) bool {
	if !d.active || len(d.req.Options) == 0 {
		return false
	}
	_, rows := d.layout(theme, width)
	for i, rr := range rows {
		if y >= rr.startY && y < rr.endY && i < len(d.req.Options) {
			d.selected = i
			d.text = nil
			d.submit()
			return true
		}
	}
	return false
}

// tuiAsker adapts the TUI's run channel into a plugin.Asker. Sends the request
// to the Bubble Tea loop and waits for its reply, or until the run context ends.
func tuiAsker(ctx context.Context, ch chan tea.Msg) plugin.Asker {
	return func(_ context.Context, req plugin.AskRequest) (plugin.AskResponse, error) {
		reply := make(chan plugin.AskResponse, 1)
		select {
		case ch <- pluginAskMsg{req: req, allowFreeText: true, title: "Question", reply: reply}:
		case <-ctx.Done():
			return plugin.AskResponse{Cancelled: true}, nil
		}
		select {
		case res := <-reply:
			return res, nil
		case <-ctx.Done():
			return plugin.AskResponse{Cancelled: true}, nil
		}
	}
}

// tuiAskUserHandler adapts the TUI's run channel into an agenttool.UserInputAskFunc.
// Multi-question requests are presented sequentially; cancelling any question
// cancels the entire request.
func tuiAskUserHandler(runCtx context.Context, ch chan tea.Msg) agenttool.UserInputAskFunc {
	return func(callCtx context.Context, req agenttool.UserInputRequest) (agenttool.UserInputResponse, error) {
		ctx := callCtx
		if ctx == nil {
			ctx = context.Background()
		}
		if runCtx != nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			stop := context.AfterFunc(runCtx, cancel)
			defer func() { stop(); cancel() }()
		}
		answers := make([]agenttool.UserInputAnswer, 0, len(req.Questions))
		total := len(req.Questions)
		for i, q := range req.Questions {
			opts := make([]plugin.AskOption, len(q.Options))
			for j, o := range q.Options {
				opts[j] = plugin.AskOption{Label: o.Label, Description: o.Description}
			}
			title := "Question"
			if total > 1 {
				title = fmt.Sprintf("Question %d/%d", i+1, total)
			}
			reply := make(chan askUserQuestionReply, 1)
			msg := pluginAskMsg{
				ctx: ctx,
				req: plugin.AskRequest{
					Question: q.Question,
					Options:  opts,
				},
				allowFreeText: q.AllowOther,
				title:         title,
				structured:    reply,
			}
			select {
			case ch <- msg:
			case <-ctx.Done():
				return agenttool.UserInputResponse{Cancelled: true, Reason: "cancelled"}, ctx.Err()
			}
			select {
			case r := <-reply:
				if r.cancelled {
					return agenttool.UserInputResponse{Cancelled: true, Reason: "user_cancelled"}, nil
				}
				answers = append(answers, agenttool.UserInputAnswer{
					ID:        q.ID,
					Selected:  r.selected,
					OtherText: r.otherText,
				})
			case <-ctx.Done():
				select {
				case ch <- pluginAskCancelMsg{structured: reply}:
				default:
				}
				return agenttool.UserInputResponse{Cancelled: true, Reason: "cancelled"}, ctx.Err()
			}
		}
		return agenttool.UserInputResponse{Answers: answers}, nil
	}
}

// installAskUserHandler installs fn on all concrete *agenttool.AskUserTool
// instances currently registered on this session.
func (s *runSession) installAskUserHandler(fn agenttool.UserInputAskFunc) {
	if s == nil {
		return
	}
	if s.agentCtx != nil {
		agenttool.SetAskUserHandler(s.agentCtx.Tools, fn, agenttool.DefaultUserInputTimeout)
	}
	if s.reg != nil {
		agenttool.SetAskUserHandler(s.reg.List(), fn, agenttool.DefaultUserInputTimeout)
	}
}

func (s *runSession) clearAskUserHandler() {
	s.installAskUserHandler(nil)
}

// installPluginAsker points the plugin manager at this run's ask dialog for its
// duration. A nil manager (no plugins loaded or no tools) is a no-op.
func (s *runSession) installPluginAsker(ctx context.Context, ch chan tea.Msg) {
	if s.plugins != nil {
		s.plugins.SetAsker(tuiAsker(ctx, ch))
	}
}

func (m Model) handleAskKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	switch key {
	case "esc", "ctrl+c":
		m.ask.finish(plugin.AskResponse{Cancelled: true})
		focusCmd := m.input.Focus()
		m.relayout()
		return m, focusCmd
	case "up":
		if n := len(m.ask.req.Options); n > 0 {
			m.ask.selected = (m.ask.selected - 1 + n) % n
		}
		return m, nil
	case "down":
		if n := len(m.ask.req.Options); n > 0 {
			m.ask.selected = (m.ask.selected + 1) % n
		}
		return m, nil
	case "backspace":
		if m.ask.allowFreeText && len(m.ask.text) > 0 {
			m.ask.text = m.ask.text[:len(m.ask.text)-1]
		}
		return m, nil
	case "enter":
		m.ask.submit()
		var focusCmd tea.Cmd
		if !m.ask.active {
			focusCmd = m.input.Focus()
		}
		m.relayout()
		return m, focusCmd
	}
	if !m.ask.allowFreeText && len(key) == 1 && key[0] >= '1' && key[0] <= '9' {
		idx := int(key[0] - '1')
		if idx >= 0 && idx < len(m.ask.req.Options) {
			m.ask.selected = idx
			m.ask.submit()
			var focusCmd tea.Cmd
			if !m.ask.active {
				focusCmd = m.input.Focus()
			}
			m.relayout()
			return m, focusCmd
		}
		return m, nil
	}
	if (key == "space" || key == " ") && m.ask.req.MultiSelect && len(m.ask.req.Options) > 0 && len(m.ask.text) == 0 {
		if m.ask.selected >= 0 && m.ask.selected < len(m.ask.checked) {
			m.ask.checked[m.ask.selected] = !m.ask.checked[m.ask.selected]
		}
		return m, nil
	}
	if m.ask.allowFreeText && msg.Text != "" {
		m.ask.text = append(m.ask.text, []rune(msg.Text)...)
	}
	return m, nil
}

func (m Model) renderAskDialogContent() string {
	width := m.width
	if width <= 0 {
		width = 80
	}
	height := m.height
	if height <= 0 {
		height = 24
	}
	lines := m.ask.view(m.theme, width)
	if len(lines) > height {
		lines = lines[:height]
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func (d askDialog) view(theme Theme, width int) []string {
	lines, _ := d.layout(theme, width)
	return lines
}

func (d askDialog) layout(theme Theme, width int) ([]string, []optionRowRange) {
	const base = "  "
	subtitle := theme.ToolBody
	accent := theme.Accent.Bold(true)
	// appendWrapped splits embedded newlines first, then wraps each paragraph to
	// the available column width (ANSI-aware) so multi-line questions and long
	// option descriptions never push the answer prompt or hints off-screen.
	appendWrapped := func(out []string, prefix, raw string, style lipgloss.Style) []string {
		prefixW := ui.Width(prefix)
		contentW := width - prefixW
		if contentW < 1 {
			contentW = 1
		}
		for _, para := range strings.Split(raw, "\n") {
			wrapped := ansi.Wrap(style.Render(para), contentW, "")
			for wi, wl := range strings.Split(wrapped, "\n") {
				p := prefix
				if wi > 0 {
					p = strings.Repeat(" ", prefixW)
				}
				out = append(out, p+wl)
			}
		}
		return out
	}

	title := d.title
	if title == "" {
		title = "Question"
	}
	sepWidth := width - 4
	if sepWidth < 0 {
		sepWidth = 0
	}
	sep := theme.ToolBody.Render(strings.Repeat("─", sepWidth))
	lines := []string{base + theme.User.Bold(true).Render(title)}
	if d.req.Header != "" {
		lines = appendWrapped(lines, base, d.req.Header, subtitle)
	}
	lines = append(lines, "")
	lines = appendWrapped(lines, base, d.req.Question, theme.Assistant)
	lines = append(lines, "")
	rows := make([]optionRowRange, 0, len(d.req.Options))
	for i, opt := range d.req.Options {
		startY := len(lines)
		cursor := "  "
		if i == d.selected {
			cursor = accent.Render("❯ ")
		}
		check := "  "
		if d.req.MultiSelect && i < len(d.checked) {
			if d.checked[i] {
				check = theme.Success.Render("[x] ")
			} else {
				check = subtitle.Render("[ ] ")
			}
		}
		prefixPlain := "      "
		if !d.req.MultiSelect {
			prefixPlain = "    "
		}
		prefixStyled := base + cursor + check
		labelStyle := theme.Assistant
		if i == d.selected {
			labelStyle = accent
		}
		labelLine := labelStyle.Render(opt.Label)
		if opt.Description != "" {
			labelLine += subtitle.Render(" - " + opt.Description)
		}
		// Keep the cursor/check prefix on the first wrapped line, continuation
		// lines align under the option text.
		prefixW := ui.Width(prefixStyled)
		contentW := width - prefixW
		if contentW < 1 {
			contentW = 1
		}
		for j, wl := range strings.Split(ansi.Wrap(labelLine, contentW, ""), "\n") {
			p := prefixPlain
			if j == 0 {
				p = prefixStyled
			}
			lines = append(lines, p+wl)
		}
		rows = append(rows, optionRowRange{startY: startY, endY: len(lines)})
	}
	if len(d.req.Options) > 0 {
		lines = append(lines, "")
	}
	if d.allowFreeText {
		answer := string(d.text)
		lines = appendWrapped(lines, base+subtitle.Render("Your answer: "), answer, theme.Assistant)
		lines[len(lines)-1] += accent.Render("▏")
		lines = append(lines, "", base+sep, "")
		hint := "↑/↓ select · Enter confirm · click option · type an answer · Esc cancel"
		if d.req.MultiSelect {
			hint = "↑/↓ select · Space toggle · Enter confirm · type an answer · Esc cancel"
		}
		lines = appendWrapped(lines, base, hint, subtitle)
	} else {
		lines = append(lines, base+sep, "")
		hint := "↑/↓ or 1-4 select · Enter confirm · click option · Esc cancel"
		lines = appendWrapped(lines, base, hint, subtitle)
	}
	return lines, rows
}
