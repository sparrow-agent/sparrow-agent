package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
	"github.com/sparrow-agent/sparrow-agent/internal/procgroup"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// External status line limits: bounded memory per run and bounded rows so the
// command can never push the composer off screen.
const (
	maxStatusLineOutput = 64 << 10
	maxStatusLineLines  = 6
	statusLineReset     = "\x1b[0m"
)

type statusLineState struct {
	command          string
	refresh          time.Duration
	timeout          time.Duration
	mirrorTranscript bool

	seq         int
	lines       []string
	inflight    bool
	inflightSeq int
	started     time.Time

	// Cached per-session metrics computed ONLY on tea-goroutine-safe points
	// (withSession, runEndMsg, compact/rebuild done) — never read from
	// agentCtx.Messages inside periodic statusLinePayload, which would race
	// with the pump goroutine during an active run.
	costUSD      float64
	linesAdded   int
	linesRemoved int
}

func newStatusLineState(opts Options) statusLineState {
	refresh := opts.StatusLineRefresh
	if refresh <= 0 {
		refresh = 2 * time.Second
	}
	if refresh < 250*time.Millisecond {
		refresh = 250 * time.Millisecond
	}
	timeout := opts.StatusLineTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return statusLineState{
		command:          strings.TrimSpace(opts.StatusLineCommand),
		refresh:          refresh,
		timeout:          timeout,
		mirrorTranscript: opts.StatusLineMirrorTranscript,
		started:          time.Now(),
	}
}

func (s statusLineState) enabled() bool { return s.command != "" }

// resetSession drops cached output and invalidates in-flight requests from the
// previous session so late completions cannot land in the new session.
func (s *statusLineState) resetSession() {
	s.seq++
	s.lines = nil
	s.inflight = false
	s.inflightSeq = 0
	s.started = time.Now()
}

type statusLineModelInfo struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name,omitempty"`
}

type statusLineWorkspace struct {
	CurrentDir string `json:"current_dir,omitempty"`
	ProjectDir string `json:"project_dir,omitempty"`
}

type statusLineCurrentUsage struct {
	InputTokens  int64 `json:"input_tokens,omitempty"`
	OutputTokens int64 `json:"output_tokens,omitempty"`
}

type statusLineContextWindow struct {
	TotalInputTokens    int64                   `json:"total_input_tokens"`
	TotalOutputTokens   int64                   `json:"total_output_tokens"`
	ContextWindowSize   int64                   `json:"context_window_size"`
	UsedPercentage      *float64                `json:"used_percentage,omitempty"`
	RemainingPercentage *float64                `json:"remaining_percentage,omitempty"`
	CurrentUsage        *statusLineCurrentUsage `json:"current_usage,omitempty"`
}

type statusLineCost struct {
	TotalCostUSD       float64 `json:"total_cost_usd"`
	TotalDurationMs    int64   `json:"total_duration_ms"`
	TotalAPIDurationMs int64   `json:"total_api_duration_ms"`
	TotalLinesAdded    int     `json:"total_lines_added"`
	TotalLinesRemoved  int     `json:"total_lines_removed"`
}

type statusLineThinking struct {
	Enabled bool `json:"enabled"`
}

type statusLineEffort struct {
	Level string `json:"level"`
}

type statusLinePayload struct {
	Model          *statusLineModelInfo     `json:"model,omitempty"`
	Workspace      *statusLineWorkspace     `json:"workspace,omitempty"`
	ContextWindow  *statusLineContextWindow `json:"context_window,omitempty"`
	Cost           *statusLineCost          `json:"cost,omitempty"`
	Thinking       *statusLineThinking      `json:"thinking,omitempty"`
	Effort         *statusLineEffort        `json:"effort,omitempty"`
	Exceeds200k    bool                     `json:"exceeds_200k_tokens"`
	TerminalWidth  int                      `json:"terminal_width"`
	AgentName      string                   `json:"agent_name"`
	SessionID      string                   `json:"session_id,omitempty"`
	TranscriptPath string                   `json:"transcript_path,omitempty"`
}

type statusLineMsg struct {
	seq   int
	lines []string
	err   error
}

type statusLineTickMsg struct{}

// statusLinePayload runs on the tea goroutine so reading live/statusBar/session
// state needs no extra locking.
func (m Model) statusLinePayload() statusLinePayload {
	p := statusLinePayload{
		TerminalWidth: m.width,
		AgentName:     "sparrow",
	}
	modelID := m.statusBar.model
	if m.live != nil && m.live.Model != "" {
		modelID = m.live.Model
	}
	if modelID != "" {
		p.Model = &statusLineModelInfo{ID: modelID, DisplayName: modelID}
	}
	if m.cwd != "" {
		p.Workspace = &statusLineWorkspace{CurrentDir: m.cwd, ProjectDir: m.cwd}
	}
	window := 0
	if m.live != nil {
		window = m.live.ContextWindow
	}
	if window <= 0 {
		window = m.opts.ContextWindow
	}
	if window > 0 {
		cw := &statusLineContextWindow{
			ContextWindowSize: int64(window),
			TotalInputTokens:  int64(m.statusBar.tokens),
		}
		if m.statusBar.contextPct >= 0 {
			used := float64(m.statusBar.contextPct)
			remaining := 100 - used
			if remaining < 0 {
				remaining = 0
			}
			cw.UsedPercentage = &used
			cw.RemainingPercentage = &remaining
		}
		if m.statusBar.tokens > 0 {
			cw.CurrentUsage = &statusLineCurrentUsage{InputTokens: int64(m.statusBar.tokens)}
		}
		p.ContextWindow = cw
	}
	level := strings.TrimSpace(m.statusBar.thinking)
	if level == "" && m.live != nil {
		level = strings.TrimSpace(string(m.live.ThinkingLevel))
	}
	if level != "" {
		p.Thinking = &statusLineThinking{Enabled: !strings.EqualFold(level, "off")}
		p.Effort = &statusLineEffort{Level: level}
	}

	var totalDuration, apiDuration int64
	var costFloat float64
	linesAdded, linesRemoved := m.statusLine.linesAdded, m.statusLine.linesRemoved
	costFloat = m.statusLine.costUSD
	if !m.statusLine.started.IsZero() {
		if d := time.Since(m.statusLine.started).Milliseconds(); d > 0 {
			totalDuration = d
		}
	}
	if m.running {
		if d := time.Since(m.spinner.start).Milliseconds(); d > 0 {
			apiDuration = d
		}
	}
	p.Cost = &statusLineCost{
		TotalCostUSD:       costFloat,
		TotalDurationMs:    totalDuration,
		TotalAPIDurationMs: apiDuration,
		TotalLinesAdded:    linesAdded,
		TotalLinesRemoved:  linesRemoved,
	}

	if m.session != nil {
		p.SessionID = m.session.header.ID
	}
	// transcript_path is exposed ONLY when the user explicitly enabled the
	// Claude Code mirror; we never invent a path or write a mirror otherwise.
	if mirror := m.statusLineMirror(); mirror.path != "" {
		p.TranscriptPath = mirror.path
	}
	p.Exceeds200k = m.statusBar.tokens > 200000
	return p
}

func countStatusDiffLines(diff string) (added, removed int) {
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
			continue
		case strings.HasPrefix(line, "+"):
			added++
		case strings.HasPrefix(line, "-"):
			removed++
		}
	}
	return added, removed
}

// foldMetrics recomputes cached cost and diff-line totals from a message list.
// Callers must only invoke this on the tea goroutine when no run pump is writing
// (session attach/reset, runEndMsg after drain, compact/rebuild completion).
func (s *statusLineState) foldMetrics(msgs []agentcore.Message) {
	var cost float64
	linesAdded, linesRemoved := 0, 0
	for _, msg := range msgs {
		switch v := msg.(type) {
		case agentcore.ToolResultMessage:
			if diff, ok := ui.DiffFromDetails(v.Details); ok {
				a, r := countStatusDiffLines(diff)
				linesAdded += a
				linesRemoved += r
			}
		case agentcore.AssistantMessage:
			if v.Usage != nil {
				cost += v.Usage.EstimatedCostUSD
			}
		}
	}
	s.costUSD = cost
	s.linesAdded = linesAdded
	s.linesRemoved = linesRemoved
}

// statusLineCmd builds one invocation tea.Cmd without mutating inflight state.
func (m Model) statusLineCmd(seq int) tea.Cmd {
	if !m.statusLine.enabled() {
		return nil
	}
	payload := m.statusLinePayload()
	mirror := m.statusLineMirror()
	return runStatusLineCmd(m.statusLine.command, payload, seq, m.statusLine.timeout, m.cwd, mirror)
}

// requestStatusLine advances the sequence and returns a fresh invocation unless
// a previous command invocation is still running (in-flight guard prevents
// overlapping process piles when refresh < timeout).
func (m *Model) requestStatusLine() tea.Cmd {
	if !m.statusLine.enabled() || m.statusLine.inflight {
		return nil
	}
	m.statusLine.seq++
	m.statusLine.inflight = true
	m.statusLine.inflightSeq = m.statusLine.seq
	return m.statusLineCmd(m.statusLine.seq)
}

func (m Model) statusLineTick() tea.Cmd {
	if !m.statusLine.enabled() {
		return nil
	}
	refresh := m.statusLine.refresh
	return tea.Tick(refresh, func(time.Time) tea.Msg { return statusLineTickMsg{} })
}

func (m Model) handleStatusLineMsg(msg statusLineMsg) (tea.Model, tea.Cmd) {
	if m.statusLine.inflight && msg.seq == m.statusLine.inflightSeq {
		m.statusLine.inflight = false
	}
	if msg.seq != m.statusLine.seq {
		// Superseded result: leave current lines (or built-in fallback) untouched.
		return m, nil
	}
	if msg.err != nil {
		// Failure falls back to the built-in status bar.
		m.statusLine.lines = nil
		m.relayout()
		return m, nil
	}
	m.statusLine.lines = msg.lines
	m.relayout()
	return m, nil
}

func runStatusLineCmd(command string, payload statusLinePayload, seq int, timeout time.Duration, dir string, mirror statusLineMirror) tea.Cmd {
	return func() tea.Msg {
		data, err := json.Marshal(payload)
		if err != nil {
			return statusLineMsg{seq: seq, err: err}
		}
		// Mirror transcript only when explicitly authorized (mirror.path set).
		if mirror.path != "" {
			mirror.write()
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		name, args := statusLineShell(command)
		cmd := exec.CommandContext(ctx, name, args...)
		if dir != "" {
			cmd.Dir = dir
		}
		// Scrub credentials (*_API_KEY/*_TOKEN/*_SECRET/SPARROW_*) before spawning an
		// external script; inject only the documented session vars (and mirror
		// CLAUDE_CONFIG_DIR when authorized and user has not set one).
		allow := map[string]string{
			"SPARROW_SESSION_ID":  payload.SessionID,
			"SPARROW_PROJECT_DIR": dir,
		}
		if mirror.path != "" && mirror.root != "" {
			if _, ok := os.LookupEnv("CLAUDE_CONFIG_DIR"); !ok {
				allow["CLAUDE_CONFIG_DIR"] = mirror.root
			}
		}
		cmd.Env = provider.ScrubEnv(os.Environ(), allow)
		cmd.Stdin = bytes.NewReader(data)
		cmd.Stderr = io.Discard
		var out limitedBuffer
		out.limit = maxStatusLineOutput
		cmd.Stdout = &out
		procgroup.Configure(cmd)
		cmd.WaitDelay = 500 * time.Millisecond

		runErr := cmd.Run()
		if ctx.Err() == context.DeadlineExceeded {
			return statusLineMsg{seq: seq, err: context.DeadlineExceeded}
		}
		if runErr != nil {
			return statusLineMsg{seq: seq, err: runErr}
		}
		return statusLineMsg{seq: seq, lines: cleanStatusLineOutput(out.String())}
	}
}

func statusLineShell(command string) (string, []string) {
	if runtime.GOOS == "windows" {
		return "powershell", []string{"-NoProfile", "-Command", command}
	}
	return "sh", []string{"-c", command}
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.limit <= 0 {
		return b.buf.Write(p)
	}
	room := b.limit - b.buf.Len()
	if room <= 0 {
		return n, nil
	}
	if len(p) > room {
		p = p[:room]
	}
	_, _ = b.buf.Write(p)
	// Report full consumption per io.Writer contract so os/exec does not
	// turn intentional truncation into io.ErrShortWrite command failure.
	return n, nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }

func cleanStatusLineOutput(out string) []string {
	out = strings.ReplaceAll(out, "\r\n", "\n")
	out = strings.ReplaceAll(out, "\r", "\n")
	out = strings.ReplaceAll(out, "\t", "    ")
	var lines []string
	for _, raw := range strings.Split(out, "\n") {
		line := sanitizeStatusLineANSI(raw)
		line = strings.TrimRight(line, " \t")
		if strings.TrimSpace(ansi.Strip(line)) == "" {
			continue
		}
		lines = append(lines, line)
		if len(lines) >= maxStatusLineLines {
			break
		}
	}
	return lines
}

// sanitizeStatusLineANSI keeps printable UTF-8 text and SGR color/style CSI
// sequences only. OSC (e.g. OSC 52 clipboard), cursor-movement CSI, DCS/APC and
// other control sequences from an external script are stripped so a status line
// cannot manipulate the terminal or clipboard through Bubble Tea's renderer.
func sanitizeStatusLineANSI(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		// Handle UTF-8-encoded C1 introducers as whole sequences (strip body too),
		// and drop all other C0/C1 control runes.
		r0, size0 := utf8.DecodeRuneInString(s[i:])
		if r0 == '\u009b' { // C1 CSI
			j := i + size0
			for j < len(s) && s[j] >= 0x20 && s[j] <= 0x3f {
				j++
			}
			if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
				j++
			}
			i = j
			continue
		}
		if r0 == '\u009d' || r0 == '\u0090' || r0 == '\u0098' || r0 == '\u009e' || r0 == '\u009f' { // C1 OSC/DCS/SOS/PM/APC
			j := i + size0
			for j < len(s) {
				if s[j] == 0x07 {
					j++
					break
				}
				if s[j] == '\u009c' {
					j++
					break
				}
				if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
					j += 2
					break
				}
				j++
			}
			i = j
			continue
		}
		c := s[i]
		if c == 0x1b {
			if i+1 >= len(s) {
				break
			}
			switch next := s[i+1]; {
			case next == '[': // CSI: strict parameter/intermediate grammar
				j := i + 2
				// SGR path: only digits, ';' and ':' parameters (exclude '<=>?' private
				// markers such as CSI >4;2m XTMODKEYS which mutates keyboard mode).
				for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == ';' || s[j] == ':') {
					j++
				}
				if j < len(s) && s[j] == 'm' {
					b.WriteString(s[i : j+1])
					i = j + 1
					continue
				}
				// Non-SGR or malformed CSI: skip parameter (0x30..0x3F) and
				// intermediate (0x20..0x2F) bytes only, never crossing a control
				// byte. Any embedded ESC/control is left for the outer loop to strip.
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x3f {
					j++
				}
				if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
					j++
				}
				i = j
				continue
			case next == ']': // OSC ... BEL or ST
				j := i + 2
				for j < len(s) {
					if s[j] == 0x07 {
						j++
						break
					}
					if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
						j += 2
						break
					}
					j++
				}
				i = j
				continue
			case next == 'P' || next == '_' || next == '^' || next == 'X': // DCS/APC/PM/SOS ... ST
				j := i + 2
				for j < len(s) {
					if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
						j += 2
						break
					}
					j++
				}
				i = j
				continue
			default:
				i += 2
				continue
			}
		}
		if c < 0x20 || c == 0x7f {
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		// unicode.IsControl rejects both C0 and C1 (U+0080–U+009F) controls,
		// closing UTF-8-encoded C1 CSI/OSC bypasses.
		if unicode.IsControl(r) {
			i += size
			continue
		}
		b.WriteRune(r)
		i += size
	}
	return b.String()
}

func renderExternalStatusLine(text string, width int) string {
	if width <= 0 || text == "" {
		return ""
	}
	out := ansi.Truncate(text, width, "…") + statusLineReset
	if w := ui.Width(out); w < width {
		out += strings.Repeat(" ", width-w)
	}
	return out
}

func (m Model) renderExternalStatusLines(width int) string {
	rendered := make([]string, len(m.statusLine.lines))
	for i, line := range m.statusLine.lines {
		rendered[i] = renderExternalStatusLine(line, width)
	}
	return strings.Join(rendered, "\n")
}

func (m Model) statusLineHeight() int {
	if m.statusLine.enabled() && len(m.statusLine.lines) > 0 {
		return len(m.statusLine.lines)
	}
	return 1
}
