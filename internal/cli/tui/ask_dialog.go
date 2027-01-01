// This file implements the TUI's plugin question dialog: when a plugin tool
// sends the host a ui/ask request during a run, the run goroutine hands the
// question to the Bubble Tea loop as pluginAskMsg. The dialog renders as a
// full-screen modal (like the theme picker), the next key presses belong to it,
// and confirming or cancelling sends the answer back to the waiting plugin.
package tui

import (
	"context"
	"strings"

	tea "charm.land/bubbletea/v2"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
)

// pluginAskMsg carries a plugin ui/ask request into the Bubble Tea update loop.
// reply receives the user's answer (buffered, so the sender never blocks after
// the modal is dismissed or the run ends).
type pluginAskMsg struct {
	req   plugin.AskRequest
	reply chan<- plugin.AskResponse
}

// askDialog is the modal question dialog state.
type askDialog struct {
	active   bool
	req      plugin.AskRequest
	reply    chan<- plugin.AskResponse
	selected int
	checked  []bool
	text     []rune
}

func (d *askDialog) open(req plugin.AskRequest, reply chan<- plugin.AskResponse) {
	d.active = true
	d.req = req
	d.reply = reply
	d.selected = 0
	d.checked = make([]bool, len(req.Options))
	d.text = nil
}

func (d *askDialog) finish(resp plugin.AskResponse) {
	if d.reply != nil {
		select {
		case d.reply <- resp:
		default:
		}
	}
	d.active = false
	d.req = plugin.AskRequest{}
	d.reply = nil
	d.checked = nil
	d.text = nil
}

func (d *askDialog) submit() {
	answer := strings.TrimSpace(string(d.text))
	if answer == "" && len(d.req.Options) > 0 {
		if d.req.MultiSelect {
			var picked []string
			for i, ok := range d.checked {
				if ok {
					picked = append(picked, d.req.Options[i].Label)
				}
			}
			answer = strings.Join(picked, ", ")
		}
		if answer == "" && d.selected >= 0 && d.selected < len(d.req.Options) {
			answer = d.req.Options[d.selected].Label
		}
	}
	if answer == "" {
		return
	}
	d.finish(plugin.AskResponse{Answer: answer})
}

// tuiAsker adapts the TUI's run channel into a plugin.Asker. Sends the request
// to the Bubble Tea loop and waits for its reply, or until the run context ends.
func tuiAsker(ctx context.Context, ch chan tea.Msg) plugin.Asker {
	return func(_ context.Context, req plugin.AskRequest) (plugin.AskResponse, error) {
		reply := make(chan plugin.AskResponse, 1)
		select {
		case ch <- pluginAskMsg{req: req, reply: reply}:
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
		m.relayout()
		return m, nil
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
		if len(m.ask.text) > 0 {
			m.ask.text = m.ask.text[:len(m.ask.text)-1]
		}
		return m, nil
	case "enter":
		m.ask.submit()
		m.relayout()
		return m, nil
	}
	if (key == "space" || key == " ") && m.ask.req.MultiSelect && len(m.ask.req.Options) > 0 && len(m.ask.text) == 0 {
		if m.ask.selected >= 0 && m.ask.selected < len(m.ask.checked) {
			m.ask.checked[m.ask.selected] = !m.ask.checked[m.ask.selected]
		}
		return m, nil
	}
	if msg.Text != "" {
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

	sepWidth := width - 4
	if sepWidth < 0 {
		sepWidth = 0
	}
	sep := theme.ToolBody.Render(strings.Repeat("─", sepWidth))
	lines := []string{base + theme.User.Bold(true).Render("Question")}
	if d.req.Header != "" {
		lines = appendWrapped(lines, base, d.req.Header, subtitle)
	}
	lines = append(lines, "")
	lines = appendWrapped(lines, base, d.req.Question, theme.Assistant)
	lines = append(lines, "")
	for i, opt := range d.req.Options {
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
	}
	if len(d.req.Options) > 0 {
		lines = append(lines, "")
	}
	answer := string(d.text)
	lines = appendWrapped(lines, base+subtitle.Render("Your answer: "), answer, theme.Assistant)
	lines[len(lines)-1] += accent.Render("▏")
	lines = append(lines, "", base+sep, "")
	hint := "↑/↓ select · Enter confirm · type an answer · Esc cancel"
	if d.req.MultiSelect {
		hint = "↑/↓ select · Space toggle · Enter confirm · type an answer · Esc cancel"
	}
	lines = appendWrapped(lines, base, hint, subtitle)
	return lines
}
