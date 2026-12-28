package agenttool

import (
	"context"
	"encoding/json"
	"runtime"
	"testing"
	"time"
)

func TestBashJobStoreWorkspaceContextAndBoundedWait(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix shell test")
	}
	wsCtx, cancel := context.WithCancel(context.Background())
	jobs := NewBashJobStoreWithContext(wsCtx)
	bt := &BashTool{Dir: t.TempDir(), Jobs: jobs}

	res, err := bt.Execute(context.Background(), "b1", json.RawMessage(`{"command":"sleep 30","run_in_background":true}`), nil)
	if err != nil || res.IsError {
		t.Fatalf("start background failed: %v %+v", err, res)
	}
	list := jobs.List()
	if len(list) != 1 {
		t.Fatalf("expected 1 job, got %d", len(list))
	}
	job := list[0]

	// Cancelling workspace context must terminate the background process even
	// without calling KillAll.
	cancel()
	doneSeen := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-job.Done():
			doneSeen = true
		default:
		}
		if doneSeen {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !doneSeen {
		t.Fatal("background job did not finish after workspace context cancel")
	}

	// Reset base context so store remains usable for an in-place candidate reset.
	jobs.SetBaseContext(context.Background())
	res2, err := bt.Execute(context.Background(), "b2", json.RawMessage(`{"command":"sleep 30","run_in_background":true}`), nil)
	if err != nil || res2.IsError {
		t.Fatalf("store not reusable after non-closing context: %v %+v", err, res2)
	}
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	start := time.Now()
	jobs.KillAndWait(wctx)
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("KillAndWait took too long: %v", elapsed)
	}
	for _, j := range jobs.List() {
		select {
		case <-j.Done():
		default:
			t.Fatalf("job %s still running after KillAndWait", j.ID)
		}
	}
}
