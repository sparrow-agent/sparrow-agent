//go:build !windows

package hooks

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCancelTerminatesHookChildren(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = (&Runner{ProjectDir: dir}).Run(ctx, HookConfig{Command: "(touch ready; sleep 1; touch leaked) & wait"}, HookInput{})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	time.Sleep(1100 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "leaked")); !os.IsNotExist(err) {
		t.Fatal("child survived cancellation")
	}
}
