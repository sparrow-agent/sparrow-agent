package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/programstatus"
)

func TestCleanStatusLineOutputStripsDangerousANSI(t *testing.T) {
	in := "\x1b[31mred\x1b[0m normal\n" +
		"\x1b]52;c;aGVsbG8=\x07after-osc52\n" +
		"\x1b]0;title-steal\x1b\\after-title\n" +
		"\x1b[2Jafter-clear\n" +
		"\r\n\t spaced \n" +
		"l3\nl4\nl5\nl6\nl7\n"
	lines := cleanStatusLineOutput(in)
	if len(lines) != 6 {
		t.Fatalf("expected max 6 non-empty lines, got %d: %v", len(lines), lines)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(lines[0], "\x1b[31mred\x1b[0m") {
		t.Fatalf("SGR color was stripped: %q", lines[0])
	}
	if strings.Contains(joined, "\x1b]") || strings.Contains(joined, "52;") || strings.Contains(joined, "[2J") || strings.Contains(joined, "title-steal") {
		t.Fatalf("dangerous escape sequence leaked: %q", joined)
	}
	if !strings.Contains(joined, "after-osc52") || !strings.Contains(joined, "after-title") || !strings.Contains(joined, "after-clear") {
		t.Fatalf("text following stripped sequences lost: %q", joined)
	}
}

func TestStatusLineRequestGuardFallbackAndHeight(t *testing.T) {
	m := NewModel(Options{StatusLineCommand: "echo hi", StatusLineRefresh: time.Second})
	m.width = 80
	m.height = 24
	m.relayout()
	baseRows := m.transcript.viewportHeight()

	cmd := m.requestStatusLine()
	if cmd == nil || !m.statusLine.inflight {
		t.Fatal("first requestStatusLine should start and mark inflight")
	}
	seq := m.statusLine.seq
	if cmd2 := m.requestStatusLine(); cmd2 != nil || m.statusLine.seq != seq {
		t.Fatal("inflight guard should suppress overlapping invocation")
	}

	// Matching completion clears inflight and applies lines.
	tm, _ := m.handleStatusLineMsg(statusLineMsg{seq: seq, lines: []string{"line1", "line2", "line3"}})
	m = tm.(Model)
	if m.statusLine.inflight || m.statusLineHeight() != 3 {
		t.Fatalf("status line height/inflight wrong: height=%d inflight=%v", m.statusLineHeight(), m.statusLine.inflight)
	}
	m.relayout()
	if rows := m.transcript.viewportHeight(); rows != baseRows-2 {
		t.Fatalf("relayout should reserve 2 extra rows for 3-line status bar: before=%d after=%d", baseRows, rows)
	}

	// Stale completion does not clobber current lines.
	tm, _ = m.handleStatusLineMsg(statusLineMsg{seq: seq - 1, err: os.ErrInvalid})
	m = tm.(Model)
	if len(m.statusLine.lines) != 3 {
		t.Fatal("stale status line result overwrote current lines")
	}

	// Error on current seq falls back to built-in bar (lines=nil, height=1).
	tm, _ = m.handleStatusLineMsg(statusLineMsg{seq: seq, err: os.ErrInvalid})
	m = tm.(Model)
	if m.statusLine.lines != nil || m.statusLineHeight() != 1 {
		t.Fatal("error should fall back to built-in bar")
	}
}

func TestRunStatusLineCmdJSONTimeoutAndMirrorGate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh script syntax test runs on unix")
	}
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	os.Unsetenv("CLAUDE_CONFIG_DIR")

	m, _ := newBtwTestModel(t, "assistant answer")
	m.cwd = t.TempDir()
	if err := m.session.persist(); err != nil {
		t.Fatal(err)
	}
	// Mirror is disabled by default even though session exists.
	m.statusLine = newStatusLineState(Options{StatusLineCommand: "true"})
	p := m.statusLinePayload()
	if p.TranscriptPath != "" || p.AgentName != "sparrow" || p.SessionID != m.session.header.ID {
		t.Fatalf("unexpected payload: %+v", p)
	}
	if m.statusLineMirror().path != "" {
		t.Fatal("mirror path must be empty when mirror_transcript=false")
	}

	// Run a command that echoes the stdin JSON + env marker into stdout, and writes
	// its received CLAUDE_CONFIG_DIR presence to a file.
	probeFile := filepath.Join(t.TempDir(), "probe.json")
	script := `python3 -c 'import sys,os,json; d=json.load(sys.stdin); d["env_claude_dir"]=os.environ.get("CLAUDE_CONFIG_DIR","<unset>"); open(sys.argv[1],"w").write(json.dumps(d))' ` + probeFile + ` && printf 'status ok\n'`
	if _, err := os.Stat(probeFile); err == nil {
		t.Fatal("unexpected leftover probe")
	}
	cmd := runStatusLineCmd(script, p, 1, 5*time.Second, m.cwd, statusLineMirror{})
	raw := cmd()
	msg, ok := raw.(statusLineMsg)
	if !ok || msg.err != nil {
		t.Fatalf("status line command failed: %+v", raw)
	}
	if len(msg.lines) != 1 || msg.lines[0] != "status ok" {
		t.Fatalf("status line lines = %v", msg.lines)
	}
	b, err := os.ReadFile(probeFile)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got["session_id"] != p.SessionID || got["transcript_path"] != nil && got["transcript_path"] != "" {
		t.Fatalf("unexpected transcript_path or session_id in payload: %v", got)
	}
	if got["env_claude_dir"] != "<unset>" {
		t.Fatalf("CLAUDE_CONFIG_DIR must not be injected without mirror, got %v", got["env_claude_dir"])
	}
	if _, err := os.Stat(filepath.Join(home, "statusline-claude")); !os.IsNotExist(err) {
		t.Fatalf("mirror root should not exist when disabled: %v", err)
	}

	// Timeout bounds slow commands.
	t0 := time.Now()
	slow := runStatusLineCmd("sleep 5", p, 2, 100*time.Millisecond, m.cwd, statusLineMirror{})()
	slowMsg := slow.(statusLineMsg)
	if slowMsg.err == nil || time.Since(t0) > 3*time.Second {
		t.Fatalf("expected fast timeout error, err=%v elapsed=%v", slowMsg.err, time.Since(t0))
	}
	// Non-zero exit yields error.
	failMsg := runStatusLineCmd("exit 7", p, 3, time.Second, m.cwd, statusLineMirror{})().(statusLineMsg)
	if failMsg.err == nil {
		t.Fatal("expected error for non-zero exit")
	}
}

func TestStatusLineMirrorLifecycleAndOSCStatusCmd(t *testing.T) {
	if runtime.GOOS == "windows" {
		// file paths and content still portable; run anyway (no shell involved).
	}
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)

	m, s := newBtwTestModel(t, "answer text")
	s.agentCtx.Messages = append(s.agentCtx.Messages, agentcore.AssistantMessage{
		RoleField: "assistant",
		Content:   agentcore.ContentList{agentcore.NewTextContent("reply body")},
		Usage:     &agentcore.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 30},
	})
	if err := m.session.persist(); err != nil {
		t.Fatal(err)
	}

	m.statusLine = newStatusLineState(Options{StatusLineCommand: "true", StatusLineMirrorTranscript: true})
	mirror := m.statusLineMirror()
	if mirror.path == "" {
		t.Fatal("expected mirror path when mirror enabled")
	}
	mirror.write()
	data, err := os.ReadFile(mirror.path)
	if err != nil {
		t.Fatalf("mirror file not written: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected user and assistant mirror lines, got %d", len(lines))
	}
	for _, ln := range lines {
		var obj map[string]any
		if err := json.Unmarshal([]byte(ln), &obj); err != nil {
			t.Fatalf("invalid mirror JSONL line: %v", err)
		}
	}
	fi, err := os.Stat(mirror.path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mirror file should be 0600, got %v (err=%v)", fi, err)
	}

	// Second unrelated session mirror must not be deleted by cleanup of first.
	otherPath := mirrorSessionPath(mirror.root, "other-session-id")
	if err := os.MkdirAll(filepath.Dir(otherPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Cleanup for current session removes current mirror, leaves other mirror.
	m.cleanupCurrentStatusLineMirror()
	if _, err := os.Stat(mirror.path); !os.IsNotExist(err) {
		t.Fatalf("current mirror should be removed on cleanup: %v", err)
	}
	if _, err := os.Stat(otherPath); err != nil {
		t.Fatalf("other session mirror must remain untouched: %v", err)
	}

	// OSC 7501 statusCmd gated by statusEnabled.
	m.statusEnabled = false
	if m.statusCmd(programstatus.Root(programstatus.StateWorking, "hi")) != nil {
		t.Fatal("statusCmd must be nil when disabled")
	}
	m.statusEnabled = true
	if m.statusCmd(programstatus.Root(programstatus.StateWorking, "hi")) == nil {
		t.Fatal("statusCmd should be non-nil when enabled and real terminal")
	}
	if m.statusCmd(programstatus.Report{State: "invalid"}) != nil {
		t.Fatal("invalid OSC report should be dropped")
	}
}

func TestMirrorUsageFromMessageInputTokens(t *testing.T) {
	cases := []struct {
		name  string
		msg   agentcore.AssistantMessage
		input int
	}{
		{
			name: "anthropic api excludes cache from input_tokens",
			msg: agentcore.AssistantMessage{
				API:   "anthropic",
				Usage: &agentcore.Usage{InputTokens: 12, OutputTokens: 9, CacheReadTokens: 400, CacheWriteTokens: 50},
			},
			input: 12,
		},
		{
			name: "anthropic provider fallback when api empty",
			msg: agentcore.AssistantMessage{
				Provider: "Anthropic",
				Usage:    &agentcore.Usage{InputTokens: 12, OutputTokens: 9, CacheReadTokens: 400, CacheWriteTokens: 50},
			},
			input: 12,
		},
		{
			name: "cache write heuristic",
			msg: agentcore.AssistantMessage{
				Usage: &agentcore.Usage{InputTokens: 12, OutputTokens: 9, CacheReadTokens: 400, CacheWriteTokens: 50},
			},
			input: 12,
		},
		{
			name: "openai subtracts cache read",
			msg: agentcore.AssistantMessage{
				API:   "openai",
				Usage: &agentcore.Usage{InputTokens: 412, OutputTokens: 9, CacheReadTokens: 400},
			},
			input: 12,
		},
		{
			name: "openai input clamped at zero",
			msg: agentcore.AssistantMessage{
				API:   "openai-completions",
				Usage: &agentcore.Usage{InputTokens: 5, CacheReadTokens: 10},
			},
			input: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mirrorUsageFromMessage(tc.msg)
			if got == nil {
				t.Fatal("mirrorUsageFromMessage returned nil")
			}
			if got.InputTokens != tc.input {
				t.Fatalf("input_tokens = %d, want %d", got.InputTokens, tc.input)
			}
			if got.CacheReadInputTokens != tc.msg.Usage.CacheReadTokens || got.CacheCreationInputTokens != tc.msg.Usage.CacheWriteTokens {
				t.Fatalf("cache tokens = (%d, %d), want (%d, %d)",
					got.CacheReadInputTokens, got.CacheCreationInputTokens,
					tc.msg.Usage.CacheReadTokens, tc.msg.Usage.CacheWriteTokens)
			}
		})
	}
}

func TestStatusLineMirrorWritesAnthropicNonCachedInputTokens(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)

	m, s := newBtwTestModel(t, "answer text")
	s.agentCtx.Messages = append(s.agentCtx.Messages, agentcore.AssistantMessage{
		RoleField: "assistant",
		API:       "anthropic",
		Content:   agentcore.ContentList{agentcore.NewTextContent("reply body")},
		Usage:     &agentcore.Usage{InputTokens: 12, OutputTokens: 9, CacheReadTokens: 400, CacheWriteTokens: 50},
	})
	if err := m.session.persist(); err != nil {
		t.Fatal(err)
	}

	m.statusLine = newStatusLineState(Options{StatusLineCommand: "true", StatusLineMirrorTranscript: true})
	mirror := m.statusLineMirror()
	mirror.write()
	data, err := os.ReadFile(mirror.path)
	if err != nil {
		t.Fatalf("mirror file not written: %v", err)
	}
	found := false
	for _, ln := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var obj struct {
			Type    string `json:"type"`
			Message struct {
				Usage mirrorUsage `json:"usage"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(ln), &obj); err != nil {
			t.Fatalf("invalid mirror JSONL line: %v", err)
		}
		if obj.Type == "assistant" {
			found = true
			if obj.Message.Usage.InputTokens != 12 || obj.Message.Usage.CacheReadInputTokens != 400 || obj.Message.Usage.CacheCreationInputTokens != 50 {
				t.Fatalf("mirrored usage = %+v, want input=12 cache_read=400 cache_creation=50", obj.Message.Usage)
			}
		}
	}
	if !found {
		t.Fatal("no assistant line in mirror JSONL")
	}
}

func TestStatusLineSessionSwitchDropsStaleInflightResult(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	m, _ := newBtwTestModel(t, "answer")
	m.statusLine = newStatusLineState(Options{StatusLineCommand: "true", StatusLineRefresh: time.Second})
	m.statusLine.lines = []string{"cached A"}
	cmd := m.requestStatusLine()
	if cmd == nil || !m.statusLine.inflight {
		t.Fatal("expected inflight request in session A")
	}
	oldSeq := m.statusLine.inflightSeq
	if err := m.session.persist(); err != nil {
		t.Fatal(err)
	}

	// /clear starts a new session; old completion arriving afterwards must be dropped.
	tm, _ := m.execSlash("/clear", true)
	m = tm.(Model)
	if m.statusLine.seq == oldSeq || m.statusLine.inflight || m.statusLine.inflightSeq != 0 || len(m.statusLine.lines) != 0 {
		t.Fatalf("status line state not reset after /clear: %+v", m.statusLine)
	}
	nextSeq := m.statusLine.seq
	tm, _ = m.handleStatusLineMsg(statusLineMsg{seq: oldSeq, lines: []string{"old status"}})
	m = tm.(Model)
	if len(m.statusLine.lines) != 0 || m.statusLine.seq != nextSeq {
		t.Fatalf("late session A result applied after /clear: %+v", m.statusLine)
	}
	if newCmd := m.requestStatusLine(); newCmd == nil {
		t.Fatal("new session should be able to request status line immediately after /clear")
	}
	curSeq := m.statusLine.seq
	tm, _ = m.handleStatusLineMsg(statusLineMsg{seq: oldSeq, lines: []string{"old status"}})
	m = tm.(Model)
	if m.statusLine.inflight != true || len(m.statusLine.lines) != 0 || m.statusLine.inflightSeq != curSeq {
		t.Fatalf("stale result cleared current inflight or wrote lines: %+v", m.statusLine)
	}

	// /resume switches to another stored session and must also invalidate in-flight state.
	seedTUISession(t, m.session.store, "sess-target-218", "other", "test-model", m.cwd, time.Now(), makeUserAssistant("q", "a"))
	resumeSeq := m.statusLine.inflightSeq
	if !m.statusLine.inflight || resumeSeq != curSeq {
		t.Fatal("expected an inflight request before /resume")
	}
	tm, _ = m.applyResumeSession("sess-target-218")
	m = tm.(Model)
	if m.statusLine.inflight || m.statusLine.inflightSeq != 0 || len(m.statusLine.lines) != 0 {
		t.Fatalf("status line state not reset after /resume: %+v", m.statusLine)
	}
	tm, _ = m.handleStatusLineMsg(statusLineMsg{seq: resumeSeq, lines: []string{"old status"}})
	m = tm.(Model)
	if len(m.statusLine.lines) != 0 || strings.Join(m.statusLine.lines, "") == "old status" {
		t.Fatalf("late session A result applied after /resume: %+v", m.statusLine)
	}
}
