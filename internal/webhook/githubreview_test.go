// Tests for the GitHub ready-for-review webhook (issue #567): signature
// verification, replay protection, event filtering, the isolated-route
// contract, and the end-to-end path from a valid delivery to a persisted
// read-only review session.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

const testPayload = `{"action":"ready_for_review","repository":{"full_name":"sparrow-agent/sparrow-agent"},"pull_request":{"number":42,"title":"Add scheduler","html_url":"https://github.com/sparrow-agent/sparrow-agent/pull/42","head":{"ref":"feat/scheduler"}}}`

// signedRequest builds a POST /github request with a valid HMAC signature.
func signedRequest(t *testing.T, secret, body, delivery, event string) *http.Request {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	req, err := http.NewRequest(http.MethodPost, "/github", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	return req
}

type recordingRunner struct {
	mu    sync.Mutex
	calls []ReviewRequest
}

func (r *recordingRunner) run(_ context.Context, req ReviewRequest) error {
	r.mu.Lock()
	r.calls = append(r.calls, req)
	r.mu.Unlock()
	return nil
}

func (r *recordingRunner) waitCalls(t *testing.T, n int) []ReviewRequest {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		got := len(r.calls)
		r.mu.Unlock()
		if got >= n {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.calls
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("runner received %d calls, want %d", len(r.calls), n)
	return nil
}

func newTestServer(t *testing.T) (*Server, *recordingRunner) {
	t.Helper()
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &recordingRunner{}
	srv := &Server{
		Secret: "test-secret",
		Store:  store,
		Runner: runner.run,
	}
	return srv, runner
}

// TestWebhookRejectsBadSignature verifies missing, malformed, and wrong
// signatures are rejected with 401 and never reach the runner.
func TestWebhookRejectsBadSignature(t *testing.T) {
	srv, runner := newTestServer(t)
	h := srv.Handler()

	// No signature header.
	req := signedRequest(t, srv.Secret, testPayload, "d-1", "pull_request")
	req.Header.Del("X-Hub-Signature-256")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("missing signature = %d, want 401", resp.Code)
	}

	// Wrong secret.
	resp = httptest.NewRecorder()
	h.ServeHTTP(resp, signedRequest(t, "other-secret", testPayload, "d-2", "pull_request"))
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("wrong secret = %d, want 401", resp.Code)
	}

	// Malformed header prefix.
	resp = httptest.NewRecorder()
	req = signedRequest(t, srv.Secret, testPayload, "d-3", "pull_request")
	req.Header.Set("X-Hub-Signature-256", "sha1=deadbeef")
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("sha1 prefix = %d, want 401", resp.Code)
	}

	if calls := runner.waitCalls(t, 0); len(calls) != 0 {
		t.Fatalf("runner called for %d rejected requests", len(calls))
	}
}

// TestWebhookReplayProtection verifies the same delivery id acts once and a
// missing delivery id never acts.
func TestWebhookReplayProtection(t *testing.T) {
	srv, runner := newTestServer(t)
	h := srv.Handler()

	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, signedRequest(t, srv.Secret, testPayload, "delivery-1", "pull_request"))
	if resp.Code != http.StatusOK {
		t.Fatalf("first delivery = %d, want 200", resp.Code)
	}

	// Replay: same delivery id, acknowledged but not acted on.
	resp = httptest.NewRecorder()
	h.ServeHTTP(resp, signedRequest(t, srv.Secret, testPayload, "delivery-1", "pull_request"))
	if resp.Code != http.StatusAccepted {
		t.Fatalf("replay = %d, want 202", resp.Code)
	}

	// Missing delivery id: acknowledged but not acted on.
	resp = httptest.NewRecorder()
	h.ServeHTTP(resp, signedRequest(t, srv.Secret, testPayload, "", "pull_request"))
	if resp.Code != http.StatusAccepted {
		t.Fatalf("missing delivery id = %d, want 202", resp.Code)
	}

	if calls := runner.waitCalls(t, 1); len(calls) != 1 {
		t.Fatalf("runner called %d times, want exactly 1", len(calls))
	}
}

// TestWebhookEventFiltering verifies only pull_request/ready_for_review events
// for the configured repo act; everything else is 202-ignored.
func TestWebhookEventFiltering(t *testing.T) {
	srv, runner := newTestServer(t)
	srv.Repo = "sparrow-agent/sparrow-agent"
	h := srv.Handler()

	cases := []struct {
		name    string
		event   string
		payload string
	}{
		{"non pull_request event", "ping", testPayload},
		{"non ready action", "pull_request", strings.Replace(testPayload, `"ready_for_review"`, `"opened"`, 1)},
		{"repo filter mismatch", "pull_request", strings.Replace(testPayload, `"sparrow-agent/sparrow-agent"`, `"other/repo"`, 1)},
	}
	for _, tc := range cases {
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, signedRequest(t, srv.Secret, tc.payload, "d-"+tc.name, tc.event))
		if resp.Code != http.StatusAccepted {
			t.Errorf("%s = %d, want 202", tc.name, resp.Code)
		}
	}

	// The accepted event still passes the repo filter.
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, signedRequest(t, srv.Secret, testPayload, "d-accept", "pull_request"))
	if resp.Code != http.StatusOK {
		t.Fatalf("accepted event = %d, want 200", resp.Code)
	}
	if calls := runner.waitCalls(t, 1); len(calls) != 1 || calls[0].Repo != "sparrow-agent/sparrow-agent" {
		t.Fatalf("runner calls = %+v, want one sparrow-agent/sparrow-agent review", calls)
	}
}

// TestWebhookRouteIsolation verifies the isolated-endpoint contract: only
// POST /github exists; every other path or method is a bare 404.
func TestWebhookRouteIsolation(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/github"},
		{http.MethodGet, "/"},
		{http.MethodPost, "/"},
		{http.MethodPost, "/github/extra"},
		{http.MethodPost, "/api"},
	} {
		req, err := http.NewRequest(tc.method, tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		if resp.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", tc.method, tc.path, resp.Code)
		}
	}
}

// TestWebhookCreatesReadOnlyReviewSession is the end-to-end proof: one valid
// delivery creates a persisted session whose first turn is the read-only
// review prompt, and the runner receives the request with the session id.
func TestWebhookCreatesReadOnlyReviewSession(t *testing.T) {
	srv, runner := newTestServer(t)
	srv.Model = "shared"
	srv.ActiveModelEntry = &pubconfig.ModelEntry{ID: "east:shared", Connection: "east", BaseURL: "https://east.invalid", Protocol: "openai"}
	h := srv.Handler()

	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, signedRequest(t, srv.Secret, testPayload, "delivery-e2e", "pull_request"))
	if resp.Code != http.StatusOK {
		t.Fatalf("delivery = %d, want 200", resp.Code)
	}

	calls := runner.waitCalls(t, 1)
	req := calls[0]
	if req.PRNumber != 42 || req.PRTitle != "Add scheduler" || req.Branch != "feat/scheduler" {
		t.Fatalf("runner request = %+v, want the parsed PR fields", req)
	}
	if req.SessionID == "" {
		t.Fatal("runner request carries no session id")
	}

	// The session is durable before the runner starts, with the review prompt
	// as its first user turn.
	header, entries, err := srv.Store.LoadEntries(req.SessionID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("session entries = %d, want 1", len(entries))
	}
	u, ok := entries[0].Message.(agentcore.UserMessage)
	if !ok {
		t.Fatalf("first entry = %T, want user message", entries[0].Message)
	}
	text := agentcore.ContentToText(u.Content)
	for _, want := range []string{"READ-ONLY", "#42", "Add scheduler"} {
		if !strings.Contains(text, want) {
			t.Errorf("prompt missing %q:\n%s", want, text)
		}
	}
	if header.Connection != "east:shared" || header.Model != "shared" || header.BaseURL != "https://east.invalid" || header.Protocol != "openai" {
		t.Fatal("review session lost model route")
	}
	if header.ID != req.SessionID {
		t.Errorf("header.ID = %q, want %q", header.ID, req.SessionID)
	}

	// The tool set is read-only: exactly read/grep/find.
	names := map[string]bool{}
	for _, t2 := range ReadOnlyTools("/") {
		names[t2.Name()] = true
	}
	if len(names) != 3 || !names["read"] || !names["grep"] || !names["find"] {
		t.Fatalf("ReadOnlyTools = %v, want exactly read/grep/find", names)
	}
}

// fakeStreamProvider answers every request with one text turn, enough to drive
// the default runner through StartRun/DrainStream.
type fakeStreamProvider struct{ calls int }

func (p *fakeStreamProvider) Name() string { return "fake" }
func (p *fakeStreamProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "fake", ID: "fake"}}
}
func (p *fakeStreamProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.calls++
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewTextContent("review complete")},
		}})
		s.Close()
	}()
	return s, nil
}

// TestDefaultRunnerPersistsReply verifies the default runner resumes the
// review session, runs the loop read-only, and appends the reply to the same
// session file.
func TestDefaultRunnerPersistsReply(t *testing.T) {
	srv, _ := newTestServer(t)
	prov := &fakeStreamProvider{}
	srv.Provider = prov
	srv.Model = "fake"
	srv.ProviderName = "fake"
	runner := srv.DefaultRunner()

	req := ReviewRequest{Repo: "sparrow-agent/sparrow-agent", PRNumber: 42, PRTitle: "Add scheduler", Prompt: ReviewPrompt(ReviewRequest{Repo: "sparrow-agent/sparrow-agent", PRNumber: 42, PRTitle: "Add scheduler"})}
	if err := srv.createReviewSession(&req); err != nil {
		t.Fatalf("createReviewSession: %v", err)
	}
	if err := runner(context.Background(), req); err != nil {
		t.Fatalf("runner: %v", err)
	}

	_, entries, err := srv.Store.LoadEntries(req.SessionID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("session entries = %d, want 2 (prompt + reply)", len(entries))
	}
	a, ok := entries[1].Message.(agentcore.AssistantMessage)
	if !ok || agentcore.ContentToText(a.Content) != "review complete" {
		t.Fatalf("second entry = %T %+v, want the assistant reply", entries[1].Message, entries[1].Message)
	}
	if prov.calls != 1 {
		t.Errorf("provider called %d times, want 1", prov.calls)
	}
}

func TestServerBuildRunConfigAppliesContextWindowAndCompaction(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Provider = &fakeStreamProvider{}
	srv.Model = "gemini-4-neon"
	srv.ProviderName = "google"

	// Fallback resolves preset ContextWindow + default compaction.
	cfgFallback := srv.buildRunConfig(ReadOnlyTools(srv.Workspace), provider.NewCredentialStore(nil))
	if cfgFallback.ContextWindow != 1_000_000 {
		t.Errorf("fallback ContextWindow = %d, want 1000000", cfgFallback.ContextWindow)
	}
	if cfgFallback.Compaction != compaction.DefaultCompactionSettings {
		t.Errorf("fallback Compaction = %+v, want default", cfgFallback.Compaction)
	}

	// Explicit Server.ContextWindow & Compaction take precedence.
	custom := compaction.DefaultCompactionSettings
	custom.MaxContext = 300_000
	srv.ContextWindow = 500_000
	srv.Compaction = custom
	cfgExplicit := srv.buildRunConfig(ReadOnlyTools(srv.Workspace), provider.NewCredentialStore(nil))
	if cfgExplicit.ContextWindow != 500_000 || cfgExplicit.Compaction.MaxContext != 300_000 {
		t.Errorf("explicit (window, maxContext) = (%d, %d), want (500000, 300000)",
			cfgExplicit.ContextWindow, cfgExplicit.Compaction.MaxContext)
	}
}

type failingStreamProvider struct{ errMsg string }

func (p *failingStreamProvider) Name() string { return "failing" }
func (p *failingStreamProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "failing", ID: "failing"}}
}
func (p *failingStreamProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	s := provider.NewAssistantMessageEventStream(1)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
		_ = s.Emit(ctx, provider.StreamErrorEvent{Message: agentcore.AssistantMessage{
			RoleField:    agentcore.RoleAssistant,
			StopReason:   agentcore.StopReasonError,
			ErrorMessage: p.errMsg,
		}})
		s.Close()
	}()
	return s, nil
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestDefaultRunnerReportsErrorStopReason verifies that a terminal
// AssistantMessage with StopReasonError/Aborted is surfaced as a returned error
// from DefaultRunner and logged to ErrOut by handleGitHub.
func TestDefaultRunnerReportsErrorStopReason(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Provider = &failingStreamProvider{errMsg: "upstream 401"}
	srv.Model = "failing"
	srv.ProviderName = "failing"
	errLog := &syncBuffer{}
	srv.ErrOut = errLog
	srv.Runner = srv.DefaultRunner()

	req := ReviewRequest{Repo: "sparrow-agent/sparrow-agent", PRNumber: 42, PRTitle: "Add scheduler", Prompt: ReviewPrompt(ReviewRequest{Repo: "sparrow-agent/sparrow-agent", PRNumber: 42, PRTitle: "Add scheduler"})}
	if err := srv.createReviewSession(&req); err != nil {
		t.Fatalf("createReviewSession: %v", err)
	}
	err := srv.Runner(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "upstream 401") {
		t.Fatalf("DefaultRunner err = %v, want error containing %q", err, "upstream 401")
	}

	_, entries, err := srv.Store.LoadEntries(req.SessionID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("session entries = %d, want 2 (prompt + error assistant msg)", len(entries))
	}

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, signedRequest(t, srv.Secret, testPayload, "d-err-1", "pull_request"))
	if rec.Code != http.StatusOK {
		t.Fatalf("handleGitHub status = %d, body = %s", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(errLog.String(), "upstream 401") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected ErrOut to contain %q, got %q", "upstream 401", errLog.String())
}

type capturingStreamProvider struct {
	mu      sync.Mutex
	lastReq provider.CompletionRequest
	calls   int
}

func (p *capturingStreamProvider) Name() string             { return "fake" }
func (p *capturingStreamProvider) Models() []provider.Model { return nil }
func (p *capturingStreamProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	p.lastReq = req
	p.calls++
	p.mu.Unlock()
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			Content:    agentcore.ContentList{agentcore.NewTextContent("ok")},
			StopReason: agentcore.StopReasonEndTurn,
		}})
		s.Close()
	}()
	return s, nil
}

func TestServerBuildRunConfigAppliesThinkingSamplingAndImageLimits(t *testing.T) {
	f64 := func(v float64) *float64 { return &v }
	prov := &capturingStreamProvider{}
	srv, _ := newTestServer(t)
	srv.Provider = prov
	srv.Model = "review-vision"
	srv.ProviderName = "openai"
	srv.ThinkingLevel = agentcore.ThinkingOff
	srv.Temperature = f64(0.2)
	srv.TopP = f64(0.85)
	srv.ActiveModelEntry = &pubconfig.ModelEntry{MaxOutputTokens: 400, ServiceTier: "priority"}
	srv.ImageLimits = &pubconfig.ImageInputLimits{MaxWidthPx: 64}

	cfg := srv.buildRunConfig(ReadOnlyTools(srv.Workspace), provider.NewCredentialStore(nil))
	if cfg.ThinkingLevel != agentcore.ThinkingOff {
		t.Fatalf("ThinkingLevel = %q, want off", cfg.ThinkingLevel)
	}
	if cfg.Temperature == nil || *cfg.Temperature != 0.2 || cfg.TopP == nil || *cfg.TopP != 0.85 {
		t.Fatalf("sampling = (%v, %v), want (0.2, 0.85)", cfg.Temperature, cfg.TopP)
	}

	// Out-of-range sampling values are sanitized out.
	srv.Temperature = f64(3.0)
	srv.TopP = f64(0)
	cfgBad := srv.buildRunConfig(ReadOnlyTools(srv.Workspace), provider.NewCredentialStore(nil))
	if cfgBad.Temperature != nil || cfgBad.TopP != nil {
		t.Fatalf("out-of-range sampling should be omitted, got (%v, %v)", cfgBad.Temperature, cfgBad.TopP)
	}

	// DefaultRunner forwards thinking/sampling and scales outbound images without mutating persisted JSONL.
	srv.Temperature = f64(0.2)
	srv.TopP = f64(0.85)
	img := image.NewRGBA(image.Rect(0, 0, 200, 100))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	origB64 := base64.StdEncoding.EncodeToString(buf.Bytes())
	now := time.Now().UTC()
	sid := "wh-img-test"
	if err := srv.Store.Save(
		session.SessionHeader{ID: sid, CreatedAt: now, UpdatedAt: now, Model: srv.Model, Provider: srv.ProviderName},
		agentcore.MessageList{
			agentcore.UserMessage{
				RoleField: agentcore.RoleUser,
				Content: agentcore.ContentList{
					agentcore.ImageContent{Type: agentcore.ContentTypeImage, Data: origB64, MimeType: "image/png"},
				},
			},
		},
	); err != nil {
		t.Fatal(err)
	}
	if err := srv.DefaultRunner()(context.Background(), ReviewRequest{SessionID: sid}); err != nil {
		t.Fatalf("DefaultRunner: %v", err)
	}
	if prov.calls != 1 {
		t.Fatalf("provider calls = %d, want 1", prov.calls)
	}
	if prov.lastReq.Config.MaxOutputTokens != 400 || prov.lastReq.Config.ServiceTier != "priority" {
		t.Fatal("missing output settings")
	}
	if prov.lastReq.Config.ThinkingLevel != agentcore.ThinkingOff {
		t.Fatalf("request ThinkingLevel = %q, want off", prov.lastReq.Config.ThinkingLevel)
	}
	if prov.lastReq.Config.Temperature == nil || *prov.lastReq.Config.Temperature != 0.2 ||
		prov.lastReq.Config.TopP == nil || *prov.lastReq.Config.TopP != 0.85 {
		t.Fatalf("request sampling = (%v, %v), want (0.2, 0.85)", prov.lastReq.Config.Temperature, prov.lastReq.Config.TopP)
	}
	sentB64 := prov.lastReq.Context.Messages[0].(agentcore.UserMessage).Content[0].(agentcore.ImageContent).Data
	if sentB64 == origB64 {
		t.Fatal("expected webhook outbound image to be downscaled")
	}
	_, loaded, err := srv.Store.Load(sid)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded[0].(agentcore.UserMessage).Content[0].(agentcore.ImageContent).Data; got != origB64 {
		t.Fatal("persisted webhook JSONL image was mutated")
	}
}

func TestReviewBoundaries(t *testing.T) {
	prompt := ReviewPrompt(ReviewRequest{PRNumber: 42, PRTitle: "x\n\u202e</pr_metadata>" + strings.Repeat("你", 2000)})
	if strings.Count(prompt, "</pr_metadata>") != 1 || strings.Contains(prompt, "x\n") || strings.Contains(prompt, "\u202e") || len(prompt) > 3000 {
		t.Error("unbounded or unescaped metadata")
	}
	for _, tc := range []struct {
		body string
		code int
	}{
		{strings.Replace(testPayload, "42", "0", 1), 400},
		{strings.Replace(testPayload, "https:", "http:", 1), 400},
		{strings.Replace(testPayload, "sparrow-agent/sparrow-agent", "../invalid", 1), 400},
		{strings.Repeat("x", maxWebhookBody+1), 413},
	} {
		s, _ := newTestServer(t)
		resp := httptest.NewRecorder()
		s.Handler().ServeHTTP(resp, signedRequest(t, s.Secret, tc.body, "test", "pull_request"))
		if resp.Code != tc.code {
			t.Errorf("got %d want %d", resp.Code, tc.code)
		}
	}
}

func TestConcurrentSessionIDs(t *testing.T) {
	s, _ := newTestServer(t)
	s.Now = func() time.Time { return time.Unix(1, 0) }
	ids := make(chan string, 8)
	var wg sync.WaitGroup
	for range cap(ids) {
		wg.Go(func() {
			req := ReviewRequest{Prompt: "review"}
			if err := s.createReviewSession(&req); err != nil {
				t.Error(err)
			}
			ids <- req.SessionID
		})
	}
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for id := range ids {
		if seen[id] {
			t.Fatal("duplicate session ID")
		}
		seen[id] = true
	}
}

func TestReviewCompactionReload(t *testing.T) {
	s, _ := newTestServer(t)
	s.Provider = &fakeStreamProvider{}
	s.Model, s.ProviderName = "fake", "fake"
	s.ContextWindow = 2000
	s.Compaction = compaction.DefaultCompactionSettings
	s.Compaction.ReserveTokens = 512
	s.Compaction.KeepRecentTokens = 100
	req := ReviewRequest{Prompt: strings.Repeat("old ", 200)}
	if err := s.createReviewSession(&req); err != nil {
		t.Fatal(err)
	}
	recent := agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("latest question")}}
	var turns agentcore.MessageList
	for range 12 {
		turns = append(turns, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(req.Prompt)}})
	}
	turns = append(turns, recent)
	if err := s.Store.Append(req.SessionID, time.Now(), turns); err != nil {
		t.Fatal(err)
	}
	if err := s.DefaultRunner()(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	_, msgs, _, err := s.Store.LoadActiveBranch(req.SessionID, "")
	if err != nil || len(msgs) < 3 {
		t.Fatalf("reload: %v, %d messages", err, len(msgs))
	}
	if summary, ok := msgs[0].(agentcore.CompactionMessage); !ok || summary.Summary != "review complete" {
		t.Errorf("missing summary: %T, calls %d, turns %d", msgs[0], s.Provider.(*fakeStreamProvider).calls, len(msgs))
	}
	if _, ok := msgs[len(msgs)-2].(agentcore.UserMessage); !ok {
		t.Error("missing retained user turn")
	}
	if _, ok := msgs[len(msgs)-1].(agentcore.AssistantMessage); !ok {
		t.Error("missing final reply")
	}
}

func TestReviewShutdownAndUnavailable(t *testing.T) {
	s, _ := newTestServer(t)
	post := func(id string) int {
		resp := httptest.NewRecorder()
		s.Handler().ServeHTTP(resp, signedRequest(t, s.Secret, testPayload, id, "pull_request"))
		return resp.Code
	}
	s.Runner = nil
	if code := post("nil"); code != 503 {
		t.Fatalf("nil runner: %d", code)
	}
	started, release := make(chan struct{}), make(chan struct{})
	s.Runner = func(ctx context.Context, _ ReviewRequest) error {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	}
	if code := post("active"); code != 200 {
		t.Fatalf("active: %d", code)
	}
	<-started
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if s.Shutdown(ctx) == nil {
		t.Error("shutdown finished during active review")
	}
	if code := post("closed"); code != 503 {
		t.Errorf("closed: %d", code)
	}
	close(release)
	wait, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if err := s.Shutdown(wait); err != nil {
		t.Fatal(err)
	}
}

func TestReviewCreationErrorPrivate(t *testing.T) {
	s, _ := newTestServer(t)
	dir := s.Store.Dir()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	s.ErrOut = &logs
	resp := httptest.NewRecorder()
	s.Handler().ServeHTTP(resp, signedRequest(t, s.Secret, testPayload, "error", "pull_request"))
	if resp.Code != 500 || resp.Body.String() != "session creation failed\n" || logs.Len() == 0 {
		t.Fatalf("error response %d %q, logs %q", resp.Code, resp.Body, logs.String())
	}
}
