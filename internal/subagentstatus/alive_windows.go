//go:build windows

package subagentstatus

// processAlive is conservative on Windows (never signals or kills a process
// and never prunes a snapshot whose owner might still be running).
func processAlive(pid int) bool {
	return pid > 0
}
