package predict

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/memory"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

type fakeMem struct {
	searches []memory.SearchOptions
	queries  []string
	byType   map[string][]memory.SearchResult
	errType  string
}

func (f *fakeMem) Search(query string, opts memory.SearchOptions) ([]memory.SearchResult, error) {
	f.searches = append(f.searches, opts)
	f.queries = append(f.queries, query)
	if opts.Type == f.errType {
		return nil, errors.New("index error")
	}
	return f.byType[opts.Type], nil
}

type fakeSessions struct {
	headers []session.SessionHeader
	msgs    map[string]agentcore.MessageList
	loadErr map[string]bool
	listErr bool
}

func (f *fakeSessions) List() ([]session.SessionHeader, error) {
	if f.listErr {
		return nil, errors.New("list error")
	}
	return f.headers, nil
}

func (f *fakeSessions) Load(id string) (session.SessionHeader, agentcore.MessageList, error) {
	for _, h := range f.headers {
		if h.ID == id {
			if f.loadErr[id] {
				return session.SessionHeader{}, nil, errors.New("load error")
			}
			return h, f.msgs[id], nil
		}
	}
	return session.SessionHeader{}, nil, errors.New("not found")
}

func userMsg(text string) agentcore.Message {
	return agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
}

func TestCollectStyleFiltersAndSources(t *testing.T) {
	proj := t.TempDir()
	otherProj := t.TempDir()
	now := time.Now()
	mem := &fakeMem{
		byType: map[string][]memory.SearchResult{
			string(memory.TypeUser): {
				{Snippet: "<<简洁>> 偏好... ", Type: memory.TypeUser},
				// Simulate a backend returning an out-of-filter type:
				{Snippet: "checkpoint secret", Type: memory.TypeCheckpoint},
			},
			string(memory.TypeFeedback): {
				{Snippet: "不要写废话", Type: memory.TypeFeedback},
			},
		},
	}
	sess := &fakeSessions{
		headers: []session.SessionHeader{
			{ID: "current", Cwd: proj, UpdatedAt: now},
			{ID: "other-proj", Cwd: otherProj, UpdatedAt: now},
			{ID: "older", Cwd: proj, UpdatedAt: now.Add(-2 * time.Hour)},
			{ID: "newer", Cwd: proj, UpdatedAt: now.Add(-time.Hour)},
		},
		msgs: map[string]agentcore.MessageList{
			"older": {
				userMsg("老提示"),
				userMsg("<system-reminder>注入</system-reminder>"),
				userMsg("User executed a shell command in the working directory:\n<bash-input>\nls -la\n</bash-input>\n<bash-output exit-code=\"0\">\nfile1\n</bash-output>"),
			},
			"newer": {
				agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("助手的话")}},
				userMsg("最新同项目提示"),
			},
			"current": {userMsg("当前会话提示不应重复")},
		},
	}
	msgs := agentcore.MessageList{userMsg("当前问题")}
	got := CollectStyle(context.Background(), StyleSources{
		Memory: mem, Sessions: sess, ProjectDir: proj, CurrentSessionID: "current",
	}, msgs)

	block := strings.Join(got, "|")
	if strings.Contains(block, "<<") || strings.Contains(block, "checkpoint secret") {
		t.Fatalf("unexpected style samples: %v", got)
	}
	if !strings.Contains(block, "简洁 偏好") || !strings.Contains(block, "不要写废话") {
		t.Fatalf("missing memory samples: %v", got)
	}
	if strings.Contains(block, "当前会话提示不应重复") || strings.Contains(block, "助手的话") || strings.Contains(block, "bash-input") || strings.Contains(block, "ls -la") {
		t.Fatalf("current session, assistant, or shell context leaked: %v", got)
	}
	// Memory comes first, then session prompts newest-first; shell output must not crowd out real prompts.
	if len(got) < 2 || got[len(got)-1] != "老提示" {
		t.Fatalf("expected older session sample last, got %v", got)
	}

	// Query for memory search must also come from the real user prompt, not a trailing shell record.
	lastShell := agentcore.ContentList{agentcore.NewTextContent("User executed a shell command in the working directory:\n<bash-input>pwd</bash-input>")}
	q := lastUserText(agentcore.MessageList{userMsg("真实问题"), agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: lastShell}})
	if q != "真实问题" {
		t.Fatalf("lastUserText returned synthetic shell context: %q", q)
	}

	for _, o := range mem.searches {
		if !o.NoRecordRecall {
			t.Fatal("style memory search must set NoRecordRecall")
		}
		if o.Type != string(memory.TypeUser) && o.Type != string(memory.TypeFeedback) {
			t.Fatalf("searched non user/feedback type %q", o.Type)
		}
	}
}

func TestCollectStyleFailOpenDedupeAndBudget(t *testing.T) {
	proj := t.TempDir()
	now := time.Now()
	sess := &fakeSessions{
		headers: []session.SessionHeader{
			{ID: "s1", Cwd: proj, UpdatedAt: now},
			{ID: "bad", Cwd: proj, UpdatedAt: now.Add(-time.Minute)},
		},
		msgs:    map[string]agentcore.MessageList{"s1": {userMsg("重复"), userMsg("重复"), userMsg("第二条")}},
		loadErr: map[string]bool{"bad": true},
	}
	mem := &fakeMem{errType: string(memory.TypeUser), byType: map[string][]memory.SearchResult{
		string(memory.TypeFeedback): {{Snippet: "反馈风格", Type: memory.TypeFeedback}},
	}}
	got := CollectStyle(context.Background(), StyleSources{Memory: mem, Sessions: sess, ProjectDir: proj}, agentcore.MessageList{userMsg("q")})
	block := strings.Join(got, "|")
	// user memory search errored (skipped), feedback succeeded, bad session failed (skipped), s1 deduped.
	if strings.Count(block, "重复") != 1 || !strings.Contains(block, "反馈风格") || !strings.Contains(block, "第二条") {
		t.Fatalf("fail-open/dedupe broken: %v", got)
	}

	// Hard budgets: max 8 samples, <=1200 chars total, each <=240 chars.
	var many []string
	for i := 0; i < 30; i++ {
		many = append(many, strings.Repeat("字", 400)+string(rune('a'+i)))
	}
	out := buildStyleBlock(many)
	lines := strings.Split(out, "\n")
	if len(lines) > maxStyleSamples || utf8Len(out) > maxStyleChars {
		t.Fatalf("budget exceeded: lines=%d chars=%d", len(lines), utf8Len(out))
	}
	for _, l := range lines {
		if utf8Len(l) > maxStyleSampleChars+2 {
			t.Fatalf("sample exceeds per-item cap: %d", utf8Len(l))
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if r := CollectStyle(ctx, StyleSources{Memory: mem, Sessions: sess, ProjectDir: proj}, agentcore.MessageList{userMsg("q")}); len(r) != 0 {
		t.Fatal("cancelled context should yield no samples")
	}
	if r := CollectStyle(context.Background(), StyleSources{}, nil); r != nil {
		t.Fatal("empty sources should return nil")
	}
}

func utf8Len(s string) int { return len([]rune(s)) }
