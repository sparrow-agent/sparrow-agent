//go:build windows

package selfupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const errAlreadyExists = syscall.Errno(183)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procCreateMutexW = kernel32.NewProc("CreateMutexW")
)

// acquireUpdateLock creates a per-executable named Windows mutex so two
// concurrent `sparrow update` invocations do not race on the same binary.
func acquireUpdateLock(execPath string) (func(), error) {
	cleaned := filepath.Clean(execPath)
	if strings.EqualFold(filepath.Base(cleaned), "spw.exe") {
		cleaned = filepath.Join(filepath.Dir(cleaned), "sparrow.exe")
	}
	sum := sha256.Sum256([]byte(strings.ToLower(cleaned)))
	name := "Local\\sparrow-update-" + hex.EncodeToString(sum[:8])
	ptr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, fmt.Errorf("selfupdate: encode update lock name: %w", err)
	}
	r1, _, callErr := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(ptr)))
	handle := syscall.Handle(r1)
	if handle == 0 {
		return nil, fmt.Errorf("selfupdate: create update lock: %w", callErr)
	}
	if callErr == errAlreadyExists {
		_ = syscall.CloseHandle(handle)
		return nil, fmt.Errorf("selfupdate: another sparrow update is already in progress for %s; please close other sparrow instances and try again", execPath)
	}
	return func() {
		_ = syscall.CloseHandle(handle)
	}, nil
}
