package session

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Store defines the public persistence and branch-query contract for sessions.
type Store interface {
	Create(header Header) (Header, error)
	Append(id string, entries ...Entry) ([]Entry, error)
	List(filter ListFilter) ([]Summary, error)
	Get(id string) (*Transcript, error)
	Delete(id string) error
	UpdateHeader(id string, mutate func(*Header) error) error
	Fork(sessionID, fromEntryID string, opts ForkOptions) (*Summary, error)
	ResolveBranch(sessionID, leafEntryID string) (*BranchResolution, error)
	Export(id string, w io.Writer, opts ExportOptions) error
}

// DefaultDir returns the default session directory ($SPARROW_HOME/sessions or
// ~/.sparrow/sessions).
func DefaultDir() (string, error) {
	homeRoot := os.Getenv("SPARROW_HOME")
	if homeRoot == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("session: resolve home dir: %w", err)
		}
		homeRoot = filepath.Join(home, ".sparrow")
	}
	return filepath.Join(homeRoot, "sessions"), nil
}

// DefaultStore opens a FileStore rooted at DefaultDir.
func DefaultStore() (*FileStore, error) {
	dir, err := DefaultDir()
	if err != nil {
		return nil, err
	}
	return NewFileStore(dir)
}

// UpdateTitle updates the human-readable title stored in a session's Header.
func UpdateTitle(store Store, id, title string) error {
	if store == nil {
		return fmt.Errorf("session: store must not be nil")
	}
	return store.UpdateHeader(id, func(h *Header) error {
		h.Title = title
		return nil
	})
}

func fmtEntryNotFound(id string) error {
	return fmt.Errorf("%w: %s", ErrEntryNotFound, id)
}
