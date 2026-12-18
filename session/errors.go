package session

import (
	"errors"
	"fmt"
)

// Sentinel errors returned by Store operations and branch resolution.
var (
	ErrSessionNotFound    = errors.New("session: not found")
	ErrSessionExists      = errors.New("session: already exists")
	ErrUnsupportedVersion = errors.New("session: unsupported schema version")
	ErrEntryNotFound      = errors.New("session: entry not found")
	ErrMissingCwd         = errors.New("session: working directory does not exist")
	ErrInvalidSessionID   = errors.New("session: invalid session id")
)

// MissingCwdError is returned when resuming a session whose recorded working
// directory no longer exists or is not a directory.
type MissingCwdError struct {
	SessionID   string
	OriginalCwd string
	Cause       error
}

// Error implements the error interface.
func (e *MissingCwdError) Error() string {
	if e.OriginalCwd == "" {
		return fmt.Sprintf("session %s: working directory missing: %v", e.SessionID, e.Cause)
	}
	return fmt.Sprintf("session %s: working directory %q does not exist: %v", e.SessionID, e.OriginalCwd, e.Cause)
}

// Unwrap returns the underlying filesystem error.
func (e *MissingCwdError) Unwrap() error { return e.Cause }

// Is reports whether target matches ErrMissingCwd so errors.Is works directly.
func (e *MissingCwdError) Is(target error) bool { return target == ErrMissingCwd }

// MissingCwdPolicy controls how higher-level session resume handles a missing
// working directory recorded on the session header.
type MissingCwdPolicy int

const (
	// MissingCwdFail returns *MissingCwdError when the recorded Cwd is absent.
	MissingCwdFail MissingCwdPolicy = iota
	// MissingCwdContinue resumes in a fallback directory without modifying Header.Cwd.
	MissingCwdContinue
	// MissingCwdFork forks a new independent session rooted at a target directory.
	MissingCwdFork
)
