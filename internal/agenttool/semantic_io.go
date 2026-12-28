package agenttool

import "context"

// ResolveWithinRoot exposes the shared file-tool boundary policy (namei symlink
// resolution + root containment) for other built-in packages such as semantic.
func ResolveWithinRoot(root, p string) (string, error) {
	return resolveWithin(root, p)
}

// WriteChecked applies original->updated to absPath using the A3 mutation
// pipeline: exact-byte and observed-version checks, snapshot journaling, atomic
// publication (preserving file mode) and change listeners. A nil recorder is
// still version-checked against original and published atomically.
func (r *FileSnapshotRecorder) WriteChecked(ctx context.Context, path string, original, updated []byte) error {
	return r.mutate(ctx, path, original, updated, true)
}
