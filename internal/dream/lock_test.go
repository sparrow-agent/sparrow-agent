package dream

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestAcquireLockMutualExclusion(t *testing.T) {
	root := t.TempDir()
	l1, err := AcquireLock(root)
	if err != nil {
		t.Fatalf("first AcquireLock: %v", err)
	}
	defer l1.Release()

	// A second acquire while the first is live must fail with ErrLocked.
	l2, err := AcquireLock(root)
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("second AcquireLock err = %v, want ErrLocked", err)
	}
	if l2 != nil {
		t.Errorf("second AcquireLock returned non-nil Lock alongside error")
	}
}

func TestAcquireLockDoesNotTouchState(t *testing.T) {
	root := t.TempDir()
	l, err := AcquireLock(root)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	defer l.Release()
	if _, err := os.Stat(filepath.Join(root, "global", "dream", "state.json")); !os.IsNotExist(err) {
		t.Errorf("AcquireLock created/left state.json (err=%v); lock must be a separate file", err)
	}
}

func TestAcquireLockMalformedTakeover(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "global", "dream")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dream.lock"), []byte("{garbage not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	l, err := AcquireLock(root)
	if err != nil {
		t.Fatalf("AcquireLock over malformed lock err = %v, want takeover success", err)
	}
	defer l.Release()
}

func TestReleaseAndReacquire(t *testing.T) {
	root := t.TempDir()
	l1, err := AcquireLock(root)
	if err != nil {
		t.Fatalf("first AcquireLock: %v", err)
	}
	if err := l1.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	// Re-acquire must succeed now that the lock is free.
	l2, err := AcquireLock(root)
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	defer l2.Release()
}

func TestReleaseDoubleCallSafe(t *testing.T) {
	root := t.TempDir()
	l, err := AcquireLock(root)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	if err := l.Release(); err != nil {
		t.Fatalf("first Release: %v", err)
	}
	// Second Release (and even after the file is gone) must not panic or error.
	if err := l.Release(); err != nil {
		t.Errorf("second Release err = %v, want nil", err)
	}
}

func TestReleaseNilSafe(t *testing.T) {
	var l *Lock
	if err := l.Release(); err != nil {
		t.Errorf("nil Lock Release err = %v, want nil", err)
	}
}

func TestLockProcesses(t *testing.T) {
	if root := os.Getenv("DREAM_TEST_LOCK_DIR"); root != "" {
		l, err := AcquireLock(root)
		if errors.Is(err, ErrLocked) {
			os.Stdout.WriteString("busy\n")
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		defer l.Release()
		os.Stdout.WriteString("won\n")
		bufio.NewReader(os.Stdin).ReadByte()
		return
	}
	root := t.TempDir()
	var cmds []*exec.Cmd
	var readers []*bufio.Reader
	for range 8 {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLockProcesses$")
		cmd.Env = append(os.Environ(), "DREAM_TEST_LOCK_DIR="+root)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { in.Close() })
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		readers = append(readers, bufio.NewReader(out))
		cmds = append(cmds, cmd)
	}
	wins := 0
	for i, r := range readers {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		switch line {
		case "won\n":
			wins++
		case "busy\n":
		default:
			t.Fatalf("child %d: %s", i, line)
		}
	}
	for _, c := range cmds {
		c.Process.Kill()
		c.Wait()
	}
	if wins != 1 {
		t.Fatalf("got %d owners", wins)
	}
	l, err := AcquireLock(root)
	if err != nil {
		t.Fatal(err)
	}
	l.Release()
}
