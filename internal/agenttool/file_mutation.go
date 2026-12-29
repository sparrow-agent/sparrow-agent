package agenttool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// The zero version denotes an absent file. A content digest catches edits
// even when a formatter preserves size and timestamps.
type fileVersion struct {
	exists bool
	digest [sha256.Size]byte
}

func versionOf(data []byte) fileVersion { return fileVersion{true, sha256.Sum256(data)} }

func inspectFile(path string, capture bool) (fileSnapshot, error) {
	s := fileSnapshot{Path: path}
	real, err := evalSymlinksPreserveMissing(path)
	if err != nil || real != path {
		return s, fmt.Errorf("path changed since resolution")
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if !info.Mode().IsRegular() {
		return s, fmt.Errorf("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return s, err
	}
	defer f.Close()
	s.Existed = true
	s.TooLarge = info.Size() > snapshotMaxBytes
	hash := sha256.New()
	var buf bytes.Buffer
	var dst io.Writer = hash
	if capture && !s.TooLarge {
		dst = io.MultiWriter(hash, &buf)
	}
	n, err := io.Copy(dst, io.LimitReader(f, info.Size()+1))
	if err != nil {
		return s, err
	}
	if n != info.Size() {
		return s, fmt.Errorf("file changed while reading")
	}
	s.Content = buf.Bytes()
	s.before.exists = true
	copy(s.before.digest[:], hash.Sum(nil))
	return s, nil
}

type observation struct {
	version fileVersion
	large   os.FileInfo
}

// observe runs with the journal lock held. Each publication replaces the
// prior object so readers can detect a concurrent write without locking I/O.
func (r *FileSnapshotRecorder) observe(path string, v observation) {
	if r.versions == nil {
		r.versions = make(map[string]*observation)
	}
	r.versions[path] = &v
}

func (r *FileSnapshotRecorder) beginRead(path string) func(observation) bool {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	prior, epoch := r.versions[path], r.epoch
	r.mu.Unlock()
	return func(v observation) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		if epoch != r.epoch {
			return false
		}
		if current := r.versions[path]; current != prior {
			// Parallel reads of identical contents may both succeed. A late
			// reader must never overwrite a newer observation.
			if current == nil {
				return false
			}
			if v.large != nil || current.large != nil {
				return sameLargeFile(current.large, v.large)
			}
			return current.version == v.version
		}
		r.observe(path, v)
		return true
	}
}

func sameLargeFile(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// mutate is shared by write and edit. Validate both the most recent tool
// observation and the exact bytes on which an edit computed its replacement.
// Publish the snapshot and change notification only after a successful write.
func (r *FileSnapshotRecorder) mutate(ctx context.Context, path string, original, updated []byte, edit bool) (err error) {
	if r != nil {
		defer func() {
			if err == nil {
				r.notifyChange(path)
			}
		}()
	}
	if r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
	}
	s, err := inspectFile(path, r != nil)
	if err != nil {
		return err
	}
	if r != nil {
		if old := r.versions[path]; old != nil {
			matches := old.version == s.before
			if old.large != nil {
				now, err := os.Stat(path)
				matches = err == nil && sameLargeFile(old.large, now)
			}
			if !matches {
				return fmt.Errorf("file changed externally; read it again before writing")
			}
		}
	}
	if edit && s.before != versionOf(original) {
		return fmt.Errorf("file changed during edit; read it again")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := publishFile(path, updated, s.before); err != nil {
		return err
	}
	if r != nil {
		s.after = versionOf(updated)
		if r.gitRoot != "" {
			s.afterGitOID = gitHashBytes(r.gitRoot, path, updated)
		}
		if first, ok := r.pending[path]; ok {
			if first.after != s.before {
				first.conflict = true
			}
			first.after = s.after
			first.afterGitOID = s.afterGitOID
			s = first
		} else {
			s.beforeGit = r.turnBaseTree == ""
			r.order = append(r.order, path)
		}
		r.pending[path] = s
		r.observe(path, observation{version: s.after})
	}
	return nil
}

// Stage replacements beside their destination, checking the version again
// immediately before rename. Create new paths exclusively to avoid clobbering
// a file that appeared during the turn.
func publishFile(path string, data []byte, expected fileVersion) error {
	if !expected.exists {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, filePerm)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0222 == 0 {
		return fmt.Errorf("not a writable regular file")
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".sparrow-write-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	current, err := inspectFile(path, false)
	if err != nil {
		return err
	}
	if current.before != expected {
		return fmt.Errorf("file changed during write; read it again")
	}
	return os.Rename(tmp.Name(), path)
}
