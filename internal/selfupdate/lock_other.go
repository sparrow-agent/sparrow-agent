//go:build !windows

package selfupdate

func acquireUpdateLock(string) (func(), error) {
	return func() {}, nil
}
