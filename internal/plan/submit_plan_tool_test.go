package plan

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestSubmitPlanTool(t *testing.T) {
	t.Run("read-only semantic marker", func(t *testing.T) {
		tl := &SubmitPlanTool{}
		if !tl.ReadOnlySemantic() {
			t.Fatal("SubmitPlanTool must report ReadOnlySemantic() == true")
		}
		if !IsReadOnlyTool(tl) {
			t.Fatal("SubmitPlanTool must pass Plan mode read-only allowlist")
		}
	})

	t.Run("valid submission invokes callback and terminates", func(t *testing.T) {
		var gotID, gotPlan, gotSummary string
		tl := &SubmitPlanTool{
			OnSubmit: func(id, planText, summary string) error {
				gotID, gotPlan, gotSummary = id, planText, summary
				return nil
			},
		}
		res, err := tl.Execute(context.Background(), "tc-1", json.RawMessage(`{"plan":"  # Plan\n- Step 1  ","summary":"  short  "}`), nil)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if res.IsError {
			t.Fatalf("unexpected tool error: %+v", res)
		}
		if res.Terminate == nil || !*res.Terminate {
			t.Fatalf("expected Terminate=true, got %v", res.Terminate)
		}
		if gotID != "tc-1" || gotPlan != "# Plan\n- Step 1" || gotSummary != "short" {
			t.Fatalf("callback got (%q, %q, %q)", gotID, gotPlan, gotSummary)
		}
	})

	t.Run("empty plan returns error without terminating", func(t *testing.T) {
		called := false
		tl := &SubmitPlanTool{OnSubmit: func(string, string, string) error { called = true; return nil }}
		res, err := tl.Execute(context.Background(), "tc-2", json.RawMessage(`{"plan":"   "}`), nil)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !res.IsError || res.Terminate != nil || called {
			t.Fatalf("expected error without terminate or callback, got res=%+v called=%v", res, called)
		}
	})

	t.Run("malformed args return error without terminating", func(t *testing.T) {
		tl := &SubmitPlanTool{}
		res, err := tl.Execute(context.Background(), "tc-3", json.RawMessage(`{bad`), nil)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !res.IsError || res.Terminate != nil {
			t.Fatalf("expected error without terminate, got %+v", res)
		}
	})

	t.Run("callback error returns tool error without terminating", func(t *testing.T) {
		tl := &SubmitPlanTool{OnSubmit: func(string, string, string) error { return errors.New("boom") }}
		res, err := tl.Execute(context.Background(), "tc-4", json.RawMessage(`{"plan":"ok"}`), nil)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !res.IsError || res.Terminate != nil {
			t.Fatalf("expected error without terminate, got %+v", res)
		}
	})
}

func TestFormatApprovedPlanMessage(t *testing.T) {
	msg := FormatApprovedPlanMessage("  # Plan\n1. Do it  ", "")
	if !strings.Contains(msg, "<approved_plan>\n# Plan\n1. Do it\n</approved_plan>") {
		t.Fatalf("unexpected message: %q", msg)
	}
	if strings.Contains(msg, "Originating planning session") {
		t.Fatalf("did not expect originating session id when empty: %q", msg)
	}

	msgFresh := FormatApprovedPlanMessage("step", "sess-old-1")
	if !strings.Contains(msgFresh, "Originating planning session: sess-old-1") {
		t.Fatalf("expected originating session id: %q", msgFresh)
	}
}
