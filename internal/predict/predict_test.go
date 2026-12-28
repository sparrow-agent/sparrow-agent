package predict

import (
	"context"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

type captureProvider struct {
	systemPrompt string
	userText     string
	config       provider.StreamConfig
	reply        string
	stopReason   string
	errMsg       string
}

func (p *captureProvider) Name() string             { return "faux" }
func (p *captureProvider) Models() []provider.Model { return nil }

func (p *captureProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.systemPrompt = req.Context.SystemPrompt
	if len(req.Context.Messages) > 0 {
		if um, ok := req.Context.Messages[0].(agentcore.UserMessage); ok {
			p.userText = agentcore.ContentToText(um.Content)
		}
	}
	p.config = req.Config
	reason := p.stopReason
	if reason == "" {
		reason = agentcore.StopReasonEndTurn
	}
	final := agentcore.AssistantMessage{
		RoleField:    agentcore.RoleAssistant,
		Content:      agentcore.ContentList{agentcore.NewTextContent(p.reply)},
		StopReason:   reason,
		ErrorMessage: p.errMsg,
	}
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
		s.Close()
	}()
	return s, nil
}

func TestGenerateStyledVsPlainAndNormalize(t *testing.T) {
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("修一下登录 bug")}},
	}

	plainProv := &captureProvider{reply: `"下一步：补测试"`}
	got, err := Generate(context.Background(), Config{Provider: plainProv, Model: "m1", ServiceTier: "flex"}, msgs)
	if err != nil {
		t.Fatal(err)
	}
	if got != "下一步：补测试" {
		t.Fatalf("Normalize result = %q", got)
	}
	if strings.Contains(plainProv.systemPrompt, "<user_style>") || strings.Contains(plainProv.userText, "<user_style>") {
		t.Fatal("plain request should not mention user_style")
	}
	if plainProv.config.ServiceTier != "flex" || plainProv.config.ThinkingLevel != agentcore.ThinkingOff {
		t.Fatalf("stream config = %+v", plainProv.config)
	}

	styledProv := &captureProvider{reply: "Prediction: 继续"}
	got, err = Generate(context.Background(), Config{
		Provider: styledProv, Model: "m1", OAuth: true,
		Style: []string{"简短回答"},
	}, msgs)
	if err != nil || got != "继续" {
		t.Fatalf("styled Generate = %q, %v", got, err)
	}
	if !strings.Contains(styledProv.systemPrompt, "<user_style>") || !strings.Contains(styledProv.userText, "<user_style>\n- 简短回答") {
		t.Fatalf("styled prompt missing style block:\n%s", styledProv.userText)
	}
	if !styledProv.config.OAuth {
		t.Fatal("OAuth flag not passed through")
	}
}

func TestGenerateValidationAndErrors(t *testing.T) {
	if _, err := Generate(context.Background(), Config{Model: "m"}, nil); err == nil {
		t.Fatal("expected error for nil provider")
	}
	prov := &captureProvider{reply: "x"}
	if _, err := Generate(context.Background(), Config{Provider: prov}, nil); err == nil {
		t.Fatal("expected error for empty model")
	}
	if _, err := Generate(context.Background(), Config{Provider: prov, Model: "m"}, nil); err != ErrNothingToPredict {
		t.Fatalf("expected ErrNothingToPredict, got %v", err)
	}
	msgs := agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}}}
	errProv := &captureProvider{reply: "", stopReason: agentcore.StopReasonError, errMsg: "boom"}
	if _, err := Generate(context.Background(), Config{Provider: errProv, Model: "m"}, msgs); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected model error, got %v", err)
	}

	long := strings.Repeat("好", MaxChars+50)
	if n := len([]rune(Normalize(long))); n != MaxChars {
		t.Fatalf("Normalize length = %d, want %d", n, MaxChars)
	}
}
