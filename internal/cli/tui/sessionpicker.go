package tui

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

// sessionPickerHint is rendered in the status bar while the /resume session
// picker overlay is open.
const sessionPickerHint = "↑/↓ move · type filter · Tab all/cwd · Enter resume · Esc cancel"

// sessionPicker is the interactive TUI overlay opened by `/resume`.
type sessionPicker struct {
	theme    Theme
	active   bool
	allItems []pubsession.Summary
	filtered []pubsession.Summary
	selected int
	activeID string
	cwd      string
	showAll  bool
	query    string
	nowFn    func() time.Time
}

func newSessionPicker(theme Theme) sessionPicker {
	return sessionPicker{theme: theme}
}

func (sp *sessionPicker) open(items []pubsession.Summary, activeID, cwd string, showAll bool, query string) {
	sp.allItems = append([]pubsession.Summary(nil), items...)
	sp.activeID = activeID
	sp.cwd = cwd
	sp.showAll = showAll
	sp.query = query
	sp.active = true
	sp.selected = 0
	sp.applyFilter()
}

func (sp *sessionPicker) close() {
	sp.active = false
	sp.allItems = nil
	sp.filtered = nil
	sp.selected = 0
	sp.query = ""
}

func (sp *sessionPicker) setItems(items []pubsession.Summary, showAll bool) {
	sp.allItems = append([]pubsession.Summary(nil), items...)
	sp.showAll = showAll
	sp.applyFilter()
}

func (sp *sessionPicker) applyFilter() {
	sp.filtered = cli.FilterSessionSummaries(sp.allItems, sp.query)
	if len(sp.filtered) == 0 {
		sp.selected = 0
		return
	}
	if sp.selected >= len(sp.filtered) || sp.selected < 0 {
		sp.selected = 0
	}
}

func (sp *sessionPicker) appendQuery(s string) {
	if s == "" {
		return
	}
	sp.query += s
	sp.selected = 0
	sp.applyFilter()
}

func (sp *sessionPicker) backspaceQuery() {
	if sp.query == "" {
		return
	}
	_, size := utf8.DecodeLastRuneInString(sp.query)
	sp.query = sp.query[:len(sp.query)-size]
	sp.selected = 0
	sp.applyFilter()
}

func (sp *sessionPicker) clearQuery() {
	if sp.query == "" {
		return
	}
	sp.query = ""
	sp.selected = 0
	sp.applyFilter()
}

func (sp *sessionPicker) moveUp() {
	if len(sp.filtered) == 0 {
		return
	}
	sp.selected--
	if sp.selected < 0 {
		sp.selected = len(sp.filtered) - 1
	}
}

func (sp *sessionPicker) moveDown() {
	if len(sp.filtered) == 0 {
		return
	}
	sp.selected++
	if sp.selected >= len(sp.filtered) {
		sp.selected = 0
	}
}

func (sp sessionPicker) current() (pubsession.Summary, bool) {
	if !sp.active || sp.selected < 0 || sp.selected >= len(sp.filtered) {
		return pubsession.Summary{}, false
	}
	return sp.filtered[sp.selected], true
}

func (sp sessionPicker) visibleCount() int {
	if !sp.active {
		return 0
	}
	if len(sp.filtered) == 0 {
		return 1 // "(no matching sessions)" row keeps rows() == view line count
	}
	if len(sp.filtered) > maxPickerRows {
		return maxPickerRows
	}
	return len(sp.filtered)
}

func (sp sessionPicker) rows() int {
	if !sp.active {
		return 0
	}
	return sp.visibleCount() + 1 // header + body rows
}

func (sp sessionPicker) window() (int, int) {
	n := len(sp.filtered)
	if n <= maxPickerRows {
		return 0, n
	}
	start := sp.selected - maxPickerRows + 1
	if start < 0 {
		start = 0
	}
	if start > n-maxPickerRows {
		start = n - maxPickerRows
	}
	return start, start + maxPickerRows
}

func (sp sessionPicker) now() time.Time {
	if sp.nowFn != nil {
		return sp.nowFn()
	}
	return time.Now()
}

func (sp sessionPicker) view(width int) string {
	if !sp.active {
		return ""
	}
	scope := "this dir"
	if sp.showAll {
		scope = "all projects"
	}
	header := fmt.Sprintf("Resume session (%s)", scope)
	if sp.query != "" {
		header += " · filter: " + sp.query
	} else {
		header += ":"
	}
	header = TruncateToWidth(header, width)

	var b strings.Builder
	b.WriteString(sp.theme.ToolHeader.Render(header))

	if len(sp.filtered) == 0 {
		b.WriteByte('\n')
		empty := TruncateToWidth("  (no matching sessions)", width)
		b.WriteString(sp.theme.System.Render(empty))
		return b.String()
	}

	rowWidth := width - 4 // reserve "› ● "
	if rowWidth < 1 {
		rowWidth = width
	}
	now := sp.now()
	start, end := sp.window()
	for i := start; i < end; i++ {
		b.WriteByte('\n')
		s := sp.filtered[i]
		mark := "  "
		if s.ID == sp.activeID {
			mark = "● "
		}
		title := firstNonEmpty(s.Title, s.ID)
		metaParts := make([]string, 0, 4)
		if age := cli.FormatSessionAge(s.UpdatedAt, now); age != "" {
			metaParts = append(metaParts, age)
		}
		metaParts = append(metaParts, fmt.Sprintf("%d msgs", s.MessageCount))
		if s.Model != "" {
			metaParts = append(metaParts, s.Model)
		}
		if sp.showAll && s.Cwd != "" {
			metaParts = append(metaParts, filepath.Base(s.Cwd))
		}
		line := title
		if len(metaParts) > 0 {
			line += "  [" + strings.Join(metaParts, " · ") + "]"
		}
		line = TruncateToWidth(line, rowWidth)
		if i == sp.selected {
			b.WriteString(sp.theme.Accent.Render("› " + mark + line))
		} else {
			b.WriteString(sp.theme.System.Render("  " + mark + line))
		}
	}
	return b.String()
}
