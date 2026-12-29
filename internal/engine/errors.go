package engine

import (
	"errors"
	"fmt"
)

var (
	// ErrInvalidConfig indicates missing or invalid EngineDeps or options.
	ErrInvalidConfig = errors.New("engine: invalid configuration")
	// ErrOutboxBlobRetired indicates a pending local outbox event references a
	// blob that remote state now marks retiring or deleted.
	ErrOutboxBlobRetired = errors.New("engine: outbox event references retired or deleted blob")
	// ErrCommitBackpressure indicates remote event-upload failures pushed the
	// local outbox past MaxPendingOutboxEvents or MaxPendingOutboxBytes.
	ErrCommitBackpressure = errors.New("engine: commit outbox backpressure limit reached")
	// ErrSourceMutated indicates a local file changed size, mtime, or identity
	// between opening and reaching EOF.
	ErrSourceMutated = errors.New("engine: source file mutated during read")
	// ErrBlobSizeMismatch indicates ErrAlreadyExists returned a remote asset
	// whose size differs from the expected encrypted size.
	ErrBlobSizeMismatch = errors.New("engine: existing remote blob size mismatch")
	// ErrDeleteAborted indicates DeleteRemote was blocked by a safety gate
	// (scan error, empty root, MaxDelete, or upload error).
	ErrDeleteAborted = errors.New("engine: remote delete aborted by safety gate")
	// ErrCaseCollision indicates two logical paths collide under case folding.
	ErrCaseCollision = errors.New("engine: case-folded path collision")
	// ErrSymlinkEscape indicates a path component resolves outside LocalRoot.
	ErrSymlinkEscape = errors.New("engine: symlink escapes destination root")
	// ErrTreeConflict indicates an S5 file-vs-descendant conflict blocks Pull.
	ErrTreeConflict = errors.New("engine: manifest tree conflict")
	// ErrNotAFile indicates StreamFile targeted a directory or tombstone.
	ErrNotAFile = errors.New("engine: logical path is not a file")
	// ErrCorruptData indicates AEAD auth failure or keyed BLAKE3 mismatch
	// after retries and replica failover.
	ErrCorruptData = errors.New("engine: corrupt data or integrity mismatch")
	// ErrNoLiveReplica indicates no non-deleted replica exists for a blob.
	ErrNoLiveReplica = errors.New("engine: no live replica available")
	// ErrRangeNotSupported indicates the backend ignored or rejected HTTP Range.
	ErrRangeNotSupported = errors.New("engine: range read not supported")
)

// TransferError captures a structured per-file or per-blob failure.
type TransferError struct {
	Op        string
	Path      string
	BlobID    string
	Retryable bool
	Cause     error
}

func (e TransferError) Error() string {
	switch {
	case e.Path != "" && e.BlobID != "":
		return fmt.Sprintf("%s %s (blob %s): %v", e.Op, e.Path, e.BlobID, e.Cause)
	case e.Path != "":
		return fmt.Sprintf("%s %s: %v", e.Op, e.Path, e.Cause)
	case e.BlobID != "":
		return fmt.Sprintf("%s (blob %s): %v", e.Op, e.BlobID, e.Cause)
	default:
		return fmt.Sprintf("%s: %v", e.Op, e.Cause)
	}
}

func (e TransferError) Unwrap() error {
	return e.Cause
}
