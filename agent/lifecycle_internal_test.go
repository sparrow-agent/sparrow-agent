package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

func TestRunContentEmptyStopReasonErrorReturnsDefaultError(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("OPENROUTER_API_KEY", "test-key")

	s, err := New(
		WithModel("test-model"),
		WithBaseURL("http://127.0.0.1:1/v1"),
		WithProtocol("openai"),
		WithAPIKey("test-key"),
		WithoutTools(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()

	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		stream := provider.NewAssistantMessageEventStream(1)
		final := agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			Model:      model,
			StopReason: agentcore.StopReasonError,
		}
		go func() {
			stream.SetResult(final)
			stream.Close()
		}()
		return stream, nil
	}

	var settled *AgentSettledEvent
	unsub := s.Subscribe(func(ev Event) {
		if se, ok := ev.(AgentSettledEvent); ok {
			cp := se
			settled = &cp
		}
	})
	defer unsub()

	_, err = s.Prompt(context.Background(), "hello")
	if err == nil || err.Error() != "provider error" {
		t.Fatalf("Prompt err = %v, want %q", err, "provider error")
	}
	if settled == nil || settled.Reason != "error" || settled.Error != "provider error" {
		t.Fatalf("settled = %+v, want reason=error error=%q", settled, "provider error")
	}
}

func TestSessionCloseKillsBackgroundBashJobs(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("OPENROUTER_API_KEY", "test-key")

	startBackground := func(t *testing.T, s *Session) (string, *agenttool.BashJobStore) {
		t.Helper()
		jobs := run.BashJobStoreFromTools(s.env.Tools)
		if jobs == nil {
			t.Fatal("expected non-nil BashJobStore")
		}
		var bashTool agentcore.AgentTool
		for _, tl := range s.env.Tools {
			if tl.Name() == "bash" {
				bashTool = tl
				break
			}
		}
		if bashTool == nil {
			t.Fatal("bash tool not found")
		}
		res, err := bashTool.Execute(context.Background(), "call-bg", json.RawMessage(`{"command":"sleep 15","run_in_background":true,"timeout_ms":15000}`), nil)
		if err != nil {
			t.Fatalf("Execute bash background: %v", err)
		}
		details, _ := res.Details.(map[string]any)
		bashID, _ := details["bash_id"].(string)
		if bashID == "" {
			t.Fatalf("missing bash_id in details: %+v", res.Details)
		}
		return bashID, jobs
	}

	t.Run("close kills running job and is idempotent", func(t *testing.T) {
		s, err := New(WithModel("openrouter/free"), WithTools("bash", "bash_output", "kill_bash"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		bashID, jobs := startBackground(t, s)
		defer jobs.KillAll()

		job, ok := jobs.Get(bashID)
		if !ok {
			t.Fatalf("job %q not found", bashID)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		outTool := &agenttool.BashOutputTool{Jobs: jobs}
		res, err := outTool.Execute(context.Background(), "call-out", json.RawMessage(`{"bash_id":"`+bashID+`"}`), nil)
		if err != nil {
			t.Fatalf("BashOutputTool.Execute: %v", err)
		}
		details, _ := res.Details.(map[string]any)
		if got, _ := details["status"].(string); got != string(agenttool.BashExited) {
			t.Fatalf("job %s status after Close = %q (content=%q), want %q", job.ID, got, agentcore.ContentToText(res.Content), agenttool.BashExited)
		}
	})

	t.Run("close kills job even after SetTools hides bash", func(t *testing.T) {
		s, err := New(WithModel("openrouter/free"), WithTools("read", "bash", "bash_output", "kill_bash"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		bashID, jobs := startBackground(t, s)
		defer jobs.KillAll()

		if err := s.SetTools("read"); err != nil {
			t.Fatalf("SetTools(read): %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		outTool := &agenttool.BashOutputTool{Jobs: jobs}
		res, err := outTool.Execute(context.Background(), "call-out", json.RawMessage(`{"bash_id":"`+bashID+`"}`), nil)
		if err != nil {
			t.Fatalf("BashOutputTool.Execute: %v", err)
		}
		details, _ := res.Details.(map[string]any)
		if got, _ := details["status"].(string); got != string(agenttool.BashExited) {
			t.Fatalf("job status after SetTools+Close = %q, want %q", got, agenttool.BashExited)
		}
	})

	t.Run("close while prompt active kills job", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		s, err := New(
			WithModel("test-model"),
			WithBaseURL(srv.URL+"/v1"),
			WithProtocol("openai"),
			WithAPIKey("test-key"),
			WithTools("bash", "bash_output", "kill_bash"),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		bashID, jobs := startBackground(t, s)
		defer jobs.KillAll()

		promptDone := make(chan error, 1)
		go func() {
			_, e := s.Prompt(context.Background(), "wait")
			promptDone <- e
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for prompt request")
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		select {
		case err := <-promptDone:
			if err == nil || (!errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "canceled")) {
				t.Fatalf("Prompt err = %v, want canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for prompt to settle")
		}
		outTool := &agenttool.BashOutputTool{Jobs: jobs}
		res, err := outTool.Execute(context.Background(), "call-out", json.RawMessage(`{"bash_id":"`+bashID+`"}`), nil)
		if err != nil {
			t.Fatalf("BashOutputTool.Execute: %v", err)
		}
		details, _ := res.Details.(map[string]any)
		if got, _ := details["status"].(string); got != string(agenttool.BashExited) {
			t.Fatalf("job status after active Close = %q, want %q", got, agenttool.BashExited)
		}
	})
}

func TestSetToolsSyncsBashBackgroundMode(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	t.Setenv("SPARROW_HOME", t.TempDir())

	s, err := New(WithModel("openrouter/free"), WithToolProfile("coding"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()

	bashOf := func(t *testing.T) *agenttool.BashTool {
		t.Helper()
		for _, tl := range s.env.Tools {
			if bt, ok := tl.(*agenttool.BashTool); ok {
				return bt
			}
		}
		t.Fatal("bash tool not found")
		return nil
	}
	hasBG := func(t *testing.T, bt *agenttool.BashTool) bool {
		t.Helper()
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(bt.Schema(), &schema); err != nil {
			t.Fatalf("unmarshal schema: %v", err)
		}
		_, ok := schema.Properties["run_in_background"]
		return ok
	}

	if bt := bashOf(t); bt.DisableBackground || !hasBG(t, bt) {
		t.Fatalf("coding profile should start with run_in_background enabled")
	}

	if err := s.SetTools("-kill_bash"); err != nil {
		t.Fatalf("SetTools(-kill_bash): %v", err)
	}
	bt := bashOf(t)
	if !bt.DisableBackground || hasBG(t, bt) || strings.Contains(bt.Description(), "run_in_background") {
		t.Fatalf("after -kill_bash, bash should hide/disable run_in_background: disabled=%v desc=%q", bt.DisableBackground, bt.Description())
	}
	res, err := bt.Execute(context.Background(), "bg", json.RawMessage(`{"command":"echo x","run_in_background":true}`), nil)
	if err != nil || !res.IsError {
		t.Fatalf("after -kill_bash, run_in_background should be rejected: err=%v isError=%v", err, res.IsError)
	}

	if err := s.SetTools("+kill_bash"); err != nil {
		t.Fatalf("SetTools(+kill_bash): %v", err)
	}
	bt = bashOf(t)
	if bt.DisableBackground || !hasBG(t, bt) || !strings.Contains(bt.Description(), "run_in_background") {
		t.Fatalf("after +kill_bash, bash should restore run_in_background: disabled=%v desc=%q", bt.DisableBackground, bt.Description())
	}
	if runtime.GOOS != "windows" {
		res, err = bt.Execute(context.Background(), "bg", json.RawMessage(`{"command":"sleep 10","run_in_background":true}`), nil)
		if err != nil || res.IsError {
			t.Fatalf("after +kill_bash, run_in_background should work: err=%v isError=%v", err, res.IsError)
		}
	}
}
