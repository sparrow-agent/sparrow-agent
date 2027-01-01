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

func TestIsVerify(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"/verify", true},
		{"/verify --deep --agent reviewer", true},
		{"  /verify --last  ", true},
		{"/verifyfoo", false},
		{"/verifyall", false},
		{"verify", false},
	} {
		if got := IsVerify(tc.in); got != tc.want {
			t.Errorf("IsVerify(%q) = %v, want %v", tc.in, got, tc.want)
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
