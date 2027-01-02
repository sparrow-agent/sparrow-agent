package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
)

const planModalHint = "↑/↓ move · 1-4 or Enter select · Esc keep planning"

var planApprovalOptions = []struct {
	title string
	desc  string
}{
	{
		title: "Implement in current context",
		desc:  "Exit Plan mode and implement the plan in this conversation",
	},
	{
		title: "Clear context and implement",
		desc:  "Start a fresh linked session with only the approved plan",
	},
	{
		title: "Execute as autonomous Goal",
		desc:  "Run the approved plan as a bounded /goal loop with verification",
	},
	{
		title: "Keep planning",
		desc:  "Close this menu and remain in read-only Plan mode",
	},
}

// planApprovalModal is the post-draft approval menu rendered when a Plan turn
// completes with a non-stale draft while the TUI is idle.
type planApprovalModal struct {
	active   bool
	selected int
	execHint string
}

func (pm *planApprovalModal) open(execHint string) {
	pm.active = true
	pm.selected = 0
	pm.execHint = strings.TrimSpace(execHint)
}

func (pm *planApprovalModal) close() {
	pm.active = false
	pm.selected = 0
	pm.execHint = ""
}

func (m Model) handlePlanModalKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	n := len(planApprovalOptions)
	switch key {
	case "esc", "ctrl+c":
		m.planModal.close()
		m.relayout()
		return m, nil
	case "up", "k":
		m.planModal.selected = (m.planModal.selected - 1 + n) % n
		return m, nil
	case "down", "j":
		m.planModal.selected = (m.planModal.selected + 1) % n
		return m, nil
	case "1", "2", "3", "4":
		choice := int(key[0] - '1')
		m.planModal.close()
		return m.confirmPlanModalChoice(choice)
	case "enter":
		choice := m.planModal.selected
		m.planModal.close()
		return m.confirmPlanModalChoice(choice)
	}
	return m, nil
}

func (m Model) renderPlanModalContent() string {
	width := m.width
	if width <= 0 {
		width = 80
	}
	height := m.height
	if height <= 0 {
		height = 24
	}
	lines := m.planModal.view(m.theme, width)
	if len(lines) > height {
		lines = lines[:height]
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func (pm planApprovalModal) view(theme Theme, width int) []string {
	const base = "  "
	accent := theme.Accent.Bold(true)
	subtitle := theme.ToolBody
	sepWidth := width - 4
	if sepWidth < 0 {
		sepWidth = 0
	}
	sep := subtitle.Render(strings.Repeat("─", sepWidth))

	lines := []string{
		base + theme.User.Bold(true).Render("Plan ready — choose how to proceed"),
	}
	if pm.execHint != "" {
		lines = append(lines, base+subtitle.Render("Execution profile: "+pm.execHint))
	}
	lines = append(lines, "")
	for i, opt := range planApprovalOptions {
		marker := "  "
		titleStyle := theme.Assistant
		if i == pm.selected {
			marker = "› "
			titleStyle = accent
		}
		lines = append(lines, base+marker+titleStyle.Render(fmt.Sprintf("%d. %s", i+1, opt.title)))
		lines = append(lines, base+"     "+subtitle.Render(opt.desc))
	}
	lines = append(lines, "", base+sep, base+subtitle.Render(planModalHint))
	return lines
}
