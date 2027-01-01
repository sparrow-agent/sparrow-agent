package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/review"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
)

type verifyTestHost struct {
	Host
	header session.SessionHeader
}

func (h verifyTestHost) Header() session.SessionHeader     { return h.header }
func (h verifyTestHost) Trust() *trust.Manager             { return nil }
func (h verifyTestHost) Cwd() string                       { return "" }
func (h verifyTestHost) Registry() *agenttool.ToolRegistry { return nil }

func TestReviewCommand(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"/verify", "/verify"},
		{"/verify --deep --agent reviewer", "/verify"},
		{"  /verify --last  ", "/verify"},
		{"/behavior diff main feature/shop", "/behavior"},
		{"/verifyfoo", ""},
		{"/verifyall", ""},
		{"verify", ""},
		{"比较 main 和 feature/shop 这两个分支", "/behavior"},
		{"查看自动验收配置", "/verify"},
		{"怎么查看自动验收配置？", ""},
	} {
		if got := ReviewCommand(tc.in); got != tc.want {
			t.Errorf("ReviewCommand(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestVerifyDispatch(t *testing.T) {
	ctx := context.Background()
	h := verifyTestHost{header: session.SessionHeader{ID: "s1"}}
	if got := Verify(ctx, h, nil, "/verify", false); !strings.Contains(got, "unavailable") {
		t.Fatalf("nil engine: %s", got)
	}
	engine := review.NewAcceptanceEngine(review.GateConfig{Cwd: t.TempDir(), ManualOnly: true})
	if got := Verify(ctx, h, engine, "/verify --last", false); !strings.Contains(got, "No verification report") {
		t.Fatalf("empty report: %s", got)
	}
	if got := Verify(ctx, h, engine, "/verify", true); !strings.Contains(got, "Read-only plan mode") {
		t.Fatalf("plan mode guard: %s", got)
	}
	// --deep --agent resolves to nil reviewer when connection cannot be found,
	// and must not panic; still guarded by readOnly/untrusted checks.
	_ = run.IndependentReviewer("")
	_ = Verify(ctx, h, engine, "/verify --deep --agent missing-conn", true)
}
