package dream

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
)

var ErrLocked = errors.New("dream: consolidation already running")

// The file stays in place across releases so contenders always lock the same
// inode. The kernel releases ownership on process exit, even after a crash.
type Lock struct{ file *flock.Flock }

func lockPath(root string) string {
	return filepath.Join(root, "global", "dream", "dream.lock")
}

func AcquireLock(root string) (*Lock, error) {
	path := lockPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	f := flock.New(path)
	ok, err := f.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrLocked
	}
	return &Lock{file: f}, nil
}

func (l *Lock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	return l.file.Unlock()
}

// LockHeld is a best-effort status probe. Run always takes its own lock.
func LockHeld(root string) bool {
	if root == "" {
		return false
	}
	if _, err := os.Stat(lockPath(root)); err != nil {
		return false
	}
	l, err := AcquireLock(root)
	if err == nil {
		l.Release()
	}
	return errors.Is(err, ErrLocked)
}
