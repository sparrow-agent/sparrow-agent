package tui

import (
	"fmt"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/prompts"
)

// maxPickerRows caps how many model entries the overlay shows at once so
// long lists scroll within a compact window above the input box.
const maxPickerRows = 10

// modelPickerHint is rendered in the status bar while the /model picker is open
// (mirroring Pi's selector footer). The status bar keeps the hint at the highest
// priority, so Enter/Ctrl+S/Esc stay visible even on narrow terminals.
const modelPickerHint = "↑/↓ move · Enter select · Ctrl+S set default · Esc cancel"

// modelPicker is the interactive TUI overlay opened by bare `/model` when
// `[[models]]` is configured in config.toml.
type modelPicker struct {
	theme        Theme
	active       bool
	items        []prompts.ModelChoice
	selected     int
	defaultModel string // configured startup default model id, marked "default"
}

func newModelPicker(theme Theme) modelPicker {
	return modelPicker{theme: theme}
}

func (mp *modelPicker) open(items []prompts.ModelChoice, defaultModel string) {
	if len(items) == 0 {
		mp.close()
		return
	}
	mp.items = items
	mp.defaultModel = defaultModel
	mp.active = true
	mp.selected = 0
	for i, it := range items {
		if it.Active {
			mp.selected = i
			break
		}
	}
}

func (mp *modelPicker) close() {
	mp.active = false
	mp.items = nil
	mp.selected = 0
}

func (mp *modelPicker) moveUp() {
	if len(mp.items) == 0 {
		return
	}
	mp.selected--
	if mp.selected < 0 {
		mp.selected = len(mp.items) - 1
	}
}

func (mp *modelPicker) moveDown() {
	if len(mp.items) == 0 {
		return
	}
	mp.selected++
	if mp.selected >= len(mp.items) {
		mp.selected = 0
	}
}

func (mp modelPicker) current() (prompts.ModelChoice, bool) {
	if !mp.active || mp.selected < 0 || mp.selected >= len(mp.items) {
		return prompts.ModelChoice{}, false
	}
	return mp.items[mp.selected], true
}

func (mp modelPicker) visibleCount() int {
	if !mp.active || len(mp.items) == 0 {
		return 0
	}
	if len(mp.items) > maxPickerRows {
		return maxPickerRows
	}
	return len(mp.items)
}

func (mp modelPicker) rows() int {
	n := mp.visibleCount()
	if n == 0 {
		return 0
	}
	return n + 1 // header + visible items
}

func (mp modelPicker) window() (int, int) {
	n := len(mp.items)
	if n <= maxPickerRows {
		return 0, n
	}
	start := mp.selected - maxPickerRows + 1
	if start < 0 {
		start = 0
	}
	if start > n-maxPickerRows {
		start = n - maxPickerRows
	}
	return start, start + maxPickerRows
}

func (mp modelPicker) view(width int) string {
	if !mp.active || len(mp.items) == 0 {
		return ""
	}
	rowWidth := width - 4 // reserve "› ● "
	if rowWidth < 1 {
		rowWidth = width
	}
	var b strings.Builder
	header := TruncateToWidth("Select model:", width)
	b.WriteString(mp.theme.ToolHeader.Render(header))

	start, end := mp.window()
	for i := start; i < end; i++ {
		b.WriteByte('\n')
		c := mp.items[i]
		mark := "  "
		if c.Active {
			mark = "● "
		}
		label := c.DisplayLabel()
		if c.Label != "" && c.Label != c.ID {
			label = fmt.Sprintf("%s (%s)", c.Label, c.ID)
		}
		meta := formatChoiceMeta(c)
		line := label
		if c.ID == mp.defaultModel {
			line += " · default"
		}
		if meta != "" {
			line += "  [" + meta + "]"
		}
		line = TruncateToWidth(line, rowWidth)
		if i == mp.selected {
			b.WriteString(mp.theme.Accent.Render("› " + mark + line))
		} else {
			b.WriteString(mp.theme.System.Render("  " + mark + line))
		}
	}
	return b.String()
}

func formatChoiceMeta(c prompts.ModelChoice) string {
	parts := make([]string, 0, 4)
	if c.Provider != "" {
		parts = append(parts, c.Provider)
	}
	if c.BaseURL != "" {
		parts = append(parts, c.BaseURL)
	}
	if c.CredStatus != "" {
		parts = append(parts, "key: "+c.CredStatus)
	}
	if c.ContextWindow > 0 {
		parts = append(parts, "ctx: "+cli.FormatTokenCount(c.ContextWindow))
	}
	return strings.Join(parts, ", ")
}
