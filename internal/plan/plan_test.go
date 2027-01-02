package plan

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/session"
)

type stubTool struct {
	name string
}

func (s stubTool) Name() string                               { return s.name }
func (s stubTool) Description() string                        { return s.name }
func (s stubTool) Schema() json.RawMessage                    { return json.RawMessage(`{"type":"object"}`) }
func (s stubTool) ExecutionMode() agentcore.ToolExecutionMode { return agentcore.ToolExecutionParallel }
func (s stubTool) Execute(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{}, nil
}

type stubSemanticTool struct {
	stubTool
	ro bool
}

func (s stubSemanticTool) ReadOnlySemantic() bool { return s.ro }

func TestEncodeDecodeState(t *testing.T) {
	cases := []struct {
		name    string
		in      PersistedState
		want    PersistedState
		wantErr bool
	}{
		{
			name: "empty mode normalized to default",
			in:   PersistedState{Draft: "d1"},
			want: PersistedState{Mode: ModeDefault, Draft: "d1"},
		},
		{
			name: "plan mode with stale draft",
			in:   PersistedState{Mode: ModePlan, Draft: "## Plan\n1. step", DraftStale: true},
			want: PersistedState{Mode: ModePlan, Draft: "## Plan\n1. step", DraftStale: true},
		},
		{
			name:    "invalid mode rejected",
			in:      PersistedState{Mode: Mode("unknown")},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := EncodeState(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("EncodeState(%+v) succeeded, want error", tc.in)
				}
				return
			}
			if err != nil {
				t.Fatalf("EncodeState: %v", err)
			}
			got, err := DecodeState(raw)
			if err != nil {
				t.Fatalf("DecodeState: %v", err)
			}
			if got != tc.want {
				t.Fatalf("round-trip = %+v, want %+v", got, tc.want)
			}
		})
	}

	t.Run("decode empty json defaults", func(t *testing.T) {
		got, err := DecodeState(nil)
		if err != nil {
			t.Fatalf("DecodeState(nil): %v", err)
		}
		if got.Mode != ModeDefault || got.Draft != "" || got.DraftStale {
			t.Fatalf("DecodeState(nil) = %+v, want default empty", got)
		}
	})

	t.Run("decode malformed json errors", func(t *testing.T) {
		if _, err := DecodeState(json.RawMessage(`{bad`)); err == nil {
			t.Fatal("expected error for malformed JSON")
		}
	})

	t.Run("decode invalid mode errors", func(t *testing.T) {
		if _, err := DecodeState(json.RawMessage(`{"mode":"yolo"}`)); err == nil {
			t.Fatal("expected error for invalid mode")
		}
	})
}

func TestResolveFromPath(t *testing.T) {
	first, _ := EncodeState(PersistedState{Mode: ModePlan, Draft: "v1"})
	second, _ := EncodeState(PersistedState{Mode: ModeDefault, Draft: "v1", DraftStale: true})

	cases := []struct {
		name      string
		entries   []session.Entry
		wantState PersistedState
		wantFound bool
	}{
		{
			name:      "empty path",
			entries:   nil,
			wantState: PersistedState{Mode: ModeDefault},
			wantFound: false,
		},
		{
			name: "ignores unrelated custom entries",
			entries: []session.Entry{
				{Type: session.EntryTypeCustom, Custom: &session.CustomData{CustomType: session.ToolSetCustomType, Data: json.RawMessage(`{"tools":["read"]}`)}},
			},
			wantState: PersistedState{Mode: ModeDefault},
			wantFound: false,
		},
		{
			name: "last valid entry wins and malformed ignored",
			entries: []session.Entry{
				{Type: session.EntryTypeCustom, Custom: &session.CustomData{CustomType: session.PlanStateCustomType, Data: first}},
				{Type: session.EntryTypeCustom, Custom: &session.CustomData{CustomType: session.PlanStateCustomType, Data: json.RawMessage(`{corrupt`)}},
				{Type: session.EntryTypeCustom, Custom: &session.CustomData{CustomType: session.PlanStateCustomType, Data: second}},
				{Type: session.EntryTypeCustom, Custom: &session.CustomData{CustomType: session.PlanStateCustomType, Data: json.RawMessage(`{"mode":"invalid"}`)}},
			},
			wantState: PersistedState{Mode: ModeDefault, Draft: "v1", DraftStale: true},
			wantFound: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, found := ResolveFromPath(tc.entries)
			if found != tc.wantFound || got != tc.wantState {
				t.Fatalf("ResolveFromPath = (%+v, %v), want (%+v, %v)", got, found, tc.wantState, tc.wantFound)
			}
		})
	}
}

func TestIsReadOnlyToolAndFilter(t *testing.T) {
	read := &agenttool.ReadTool{Root: t.TempDir()}
	grep := &agenttool.GrepTool{Root: t.TempDir()}
	find := &agenttool.FindTool{Root: t.TempDir()}
	ls := &agenttool.LsTool{Root: t.TempDir()}
	bash := &agenttool.BashTool{Dir: t.TempDir()}
	semRO := stubSemanticTool{stubTool: stubTool{name: "repo_map"}, ro: true}
	semRW := stubSemanticTool{stubTool: stubTool{name: "semantic_edit"}, ro: false}
	plugin := stubTool{name: "plugin_tool"}

	cases := []struct {
		name string
		tool agentcore.AgentTool
		want bool
	}{
		{"nil", nil, false},
		{"read", read, true},
		{"grep", grep, true},
		{"find", find, true},
		{"ls", ls, true},
		{"semantic read-only", semRO, true},
		{"semantic read-write", semRW, false},
		{"bash", bash, false},
		{"plugin", plugin, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsReadOnlyTool(tc.tool); got != tc.want {
				t.Fatalf("IsReadOnlyTool(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}

	t.Run("filters active tools into narrowed registry", func(t *testing.T) {
		fallbackCalled := false
		tools, reg := FilterReadOnlyTools([]agentcore.AgentTool{read, bash, semRO, semRW, plugin}, func() []agentcore.AgentTool {
			fallbackCalled = true
			return []agentcore.AgentTool{grep}
		})
		if fallbackCalled {
			t.Fatal("fallback should not be called when read-only tools already exist")
		}
		if len(tools) != 2 || len(reg.List()) != 2 {
			t.Fatalf("got %d tools / %d reg entries, want 2", len(tools), len(reg.List()))
		}
		if _, ok := reg.Get("bash"); ok {
			t.Fatal("bash must be excluded from plan registry")
		}
		if _, ok := reg.Get("repo_map"); !ok {
			t.Fatal("repo_map must be allowed in plan registry")
		}
	})

	t.Run("fallback invoked only when non-empty active filtered empty", func(t *testing.T) {
		called := 0
		tools, reg := FilterReadOnlyTools([]agentcore.AgentTool{bash, plugin}, func() []agentcore.AgentTool {
			called++
			return []agentcore.AgentTool{find, ls, plugin}
		})
		if called != 1 {
			t.Fatalf("fallback called %d times, want 1", called)
		}
		if len(tools) != 2 || len(reg.List()) != 2 {
			t.Fatalf("got %d tools / %d reg entries, want 2 (plugin filtered out)", len(tools), len(reg.List()))
		}
	})

	t.Run("fallback not invoked when active is empty", func(t *testing.T) {
		called := false
		tools, reg := FilterReadOnlyTools(nil, func() []agentcore.AgentTool {
			called = true
			return []agentcore.AgentTool{read}
		})
		if called || len(tools) != 0 || len(reg.List()) != 0 {
			t.Fatalf("empty active should stay empty: called=%v len=%d", called, len(tools))
		}
	})
}

func TestExtractTurnDraft(t *testing.T) {
	cases := []struct {
		name   string
		msg    agentcore.AssistantMessage
		want   string
		wantOK bool
	}{
		{
			name:   "normal text reply",
			msg:    agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("  # Plan\n1. Do X  ")}, StopReason: agentcore.StopReasonEndTurn},
			want:   "# Plan\n1. Do X",
			wantOK: true,
		},
		{
			name:   "blank text ignored",
			msg:    agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("   \n\t ")}, StopReason: agentcore.StopReasonEndTurn},
			wantOK: false,
		},
		{
			name: "tool call turn ignored",
			msg: agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.NewTextContent("reading file"),
					agentcore.ToolCallContent{ID: "c1", Name: "read"},
				},
				StopReason: agentcore.StopReasonToolUse,
			},
			wantOK: false,
		},
		{
			name:   "aborted ignored",
			msg:    agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("partial")}, StopReason: agentcore.StopReasonAborted},
			wantOK: false,
		},
		{
			name:   "error ignored",
			msg:    agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("partial")}, StopReason: agentcore.StopReasonError},
			wantOK: false,
		},
		{
			name:   "length truncated ignored",
			msg:    agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("partial")}, StopReason: agentcore.StopReasonLength},
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ExtractTurnDraft(agentcore.TurnEndEvent{Message: tc.msg})
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("ExtractTurnDraft = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
