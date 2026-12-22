package tui

import (
	"context"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/mattn/go-runewidth"

	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
)

const fileMenuMaxCandidates = 32

// fileTokenAtCursor checks whether the cursor at (row, col) in value sits
// inside an @file mention (either bare @query or open quoted @"query).
// Inline emails (no leading whitespace) and @image: tokens are ignored.
func fileTokenAtCursor(value string, row, col int) (query string, startCol, endCol int, ok bool) {
	lines := strings.Split(value, "\n")
	if row < 0 || row >= len(lines) {
		return "", 0, 0, false
	}
	runes := []rune(lines[row])
	if col < 0 {
		col = 0
	}
	if col > len(runes) {
		col = len(runes)
	}

	// Check for an open @"..." token containing spaces before the cursor.
	for i := col - 1; i >= 1; i-- {
		if runes[i] == '"' {
			if runes[i-1] == '@' && (i-1 == 0 || unicode.IsSpace(runes[i-2])) {
				start := i - 1
				end := col
				for end < len(runes) && runes[end] != '"' {
					end++
				}
				if end < len(runes) && runes[end] == '"' {
					end++
				}
				return string(runes[i+1 : col]), start, end, true
			}
			// Encountered a closing quote before any @" -> not inside an open quote.
			break
		}
	}

	start := col
	for start > 0 && !unicode.IsSpace(runes[start-1]) {
		start--
	}
	if start >= len(runes) || runes[start] != '@' {
		return "", 0, 0, false
	}
	if start > 0 && !unicode.IsSpace(runes[start-1]) {
		return "", 0, 0, false
	}

	end := col
	for end < len(runes) && !unicode.IsSpace(runes[end]) {
		end++
	}
	tokenBody := string(runes[start+1 : end])
	if strings.HasPrefix(tokenBody, "image:") {
		return "", 0, 0, false
	}
	// If the token is an already-closed quoted mention (@"a b") with cursor at
	// the end, do not re-open the picker.
	if strings.HasPrefix(tokenBody, `"`) && strings.HasSuffix(tokenBody, `"`) && len(tokenBody) >= 2 && col == end {
		return "", 0, 0, false
	}
	return string(runes[start+1 : col]), start, end, true
}

// formatFileMention formats an @file or @dir mention for insertion into the
// composer, quoting paths that contain whitespace.
func formatFileMention(entry ui.FileEntry, addTrailingSpace bool) string {
	var out string
	if strings.ContainsAny(entry.Path, " \t") {
		out = `@"` + entry.Path + `"`
	} else {
		out = "@" + entry.Path
	}
	if addTrailingSpace {
		out += " "
	}
	return out
}

// fileMenu is the @ file/directory autocomplete popup rendered above the composer.
type fileMenu struct {
	theme          Theme
	active         bool
	loading        bool
	filtered       []ui.FileEntry
	selected       int
	row            int
	startCol       int
	endCol         int
	dismissed      bool
	dismissedRow   int
	dismissedStart int
}

func newFileMenu(theme Theme) fileMenu {
	return fileMenu{theme: theme}
}

func (mn *fileMenu) isDismissedAt(row, startCol int) bool {
	return mn.dismissed && mn.dismissedRow == row && mn.dismissedStart == startCol
}

func (mn *fileMenu) setLoading(row, startCol, endCol int) {
	if mn.isDismissedAt(row, startCol) {
		return
	}
	mn.active = true
	mn.loading = true
	mn.filtered = nil
	mn.selected = 0
	mn.row = row
	mn.startCol = startCol
	mn.endCol = endCol
}

func (mn *fileMenu) setFiltered(entries []ui.FileEntry, row, startCol, endCol int) {
	if mn.isDismissedAt(row, startCol) {
		mn.active = false
		return
	}
	mn.dismissed = false
	mn.loading = false
	mn.row = row
	mn.startCol = startCol
	mn.endCol = endCol
	mn.filtered = entries
	mn.active = len(entries) > 0
	if mn.selected >= len(entries) || mn.selected < 0 {
		mn.selected = 0
	}
}

func (mn *fileMenu) refresh(query string, row, startCol, endCol int, entries []ui.FileEntry) {
	if mn.isDismissedAt(row, startCol) {
		mn.active = false
		return
	}
	out := ui.FuzzyMatchFiles(entries, query, fileMenuMaxCandidates)
	mn.setFiltered(out, row, startCol, endCol)
}

func (mn *fileMenu) dismiss() {
	mn.dismissed = true
	mn.dismissedRow = mn.row
	mn.dismissedStart = mn.startCol
	mn.active = false
	mn.loading = false
	mn.filtered = nil
	mn.selected = 0
}

func (mn *fileMenu) close() {
	mn.active = false
	mn.loading = false
	mn.filtered = nil
	mn.selected = 0
	mn.dismissed = false
}

func (mn *fileMenu) moveUp() {
	if len(mn.filtered) == 0 {
		return
	}
	mn.selected--
	if mn.selected < 0 {
		mn.selected = len(mn.filtered) - 1
	}
}

func (mn *fileMenu) moveDown() {
	if len(mn.filtered) == 0 {
		return
	}
	mn.selected++
	if mn.selected >= len(mn.filtered) {
		mn.selected = 0
	}
}

func (mn fileMenu) current() (ui.FileEntry, bool) {
	if !mn.active || mn.selected < 0 || mn.selected >= len(mn.filtered) {
		return ui.FileEntry{}, false
	}
	return mn.filtered[mn.selected], true
}

func (mn fileMenu) rows() int {
	if !mn.active {
		return 0
	}
	if mn.loading && len(mn.filtered) == 0 {
		return 1
	}
	if len(mn.filtered) == 0 {
		return 0
	}
	if len(mn.filtered) > maxMenuRows {
		return maxMenuRows
	}
	return len(mn.filtered)
}

func (mn fileMenu) window() (int, int) {
	n := len(mn.filtered)
	if n <= maxMenuRows {
		return 0, n
	}
	start := mn.selected - maxMenuRows + 1
	if start < 0 {
		start = 0
	}
	if start > n-maxMenuRows {
		start = n - maxMenuRows
	}
	return start, start + maxMenuRows
}

func (mn fileMenu) view(width int) string {
	if !mn.active {
		return ""
	}
	if mn.loading && len(mn.filtered) == 0 {
		return mn.theme.System.Render(TruncateToWidth("  Searching files…", width))
	}
	if len(mn.filtered) == 0 {
		return ""
	}
	start, end := mn.window()
	rowWidth := width - 2
	if rowWidth < 1 {
		rowWidth = width
	}
	var b strings.Builder
	for i := start; i < end; i++ {
		e := mn.filtered[i]
		line := truncateFileMenuLine(e.Path, rowWidth)
		if i == mn.selected {
			b.WriteString(mn.theme.Accent.Render("› " + line))
		} else {
			b.WriteString(mn.theme.System.Render("  " + line))
		}
		if i < end-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// truncateFileMenuLine renders "@"+path within width columns. When a long
// absolute path overflows, it keeps the leading "@…" and as many trailing runes
// as fit so the filename remains visible.
func truncateFileMenuLine(path string, width int) string {
	full := "@" + path
	if width <= 0 {
		return ""
	}
	if ui.Width(full) <= width {
		return full
	}
	prefix := "@" + ellipsis
	prefixW := ui.Width(prefix)
	if width <= prefixW {
		return TruncateToWidth(full, width)
	}
	budget := width - prefixW
	runes := []rune(path)
	used := 0
	start := len(runes)
	for i := len(runes) - 1; i >= 0; i-- {
		rw := runewidth.RuneWidth(runes[i])
		if used+rw > budget {
			break
		}
		used += rw
		start = i
	}
	return prefix + string(runes[start:])
}

func fetchFileIndexCmd(cwd string, fn func(string) ([]ui.FileEntry, error)) tea.Cmd {
	return func() tea.Msg {
		var (
			entries []ui.FileEntry
			err     error
		)
		if fn != nil {
			entries, err = fn(cwd)
		} else {
			entries, err = ui.ListWorkspaceFiles(context.Background(), cwd, 0)
		}
		return fileIndexMsg{entries: entries, err: err}
	}
}

func fetchAbsDirCmd(fsDir string, fn func(string) ([]ui.FileEntry, error)) tea.Cmd {
	return func() tea.Msg {
		var (
			entries []ui.FileEntry
			err     error
		)
		if fn != nil {
			entries, err = fn(fsDir)
		} else {
			entries, err = ui.ListDirectoryEntries(fsDir)
		}
		return absDirListMsg{fsDir: fsDir, entries: entries, err: err}
	}
}
