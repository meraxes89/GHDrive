package storage

import (
	"errors"
	"fmt"
)

// Sentinel errors exposed by S3 storage backends.
var (
	ErrNotFound            = errors.New("not found")
	ErrAlreadyExists       = errors.New("asset already exists")
	ErrUploadInProgress    = errors.New("upload already in progress")
	ErrVolumeNotEmpty      = errors.New("volume is not empty")
	ErrVolumeFull          = errors.New("volume asset limit reached")
	ErrAssetTooLarge       = errors.New("asset exceeds maximum size")
	ErrRangeNotSatisfiable = errors.New("range not satisfiable")
	ErrRangeNotSupported   = errors.New("range requests not supported by server")
	ErrRateLimited         = errors.New("rate limit exceeded")
	ErrUnauthorized        = errors.New("unauthorized or forbidden")
	ErrInvalidName         = errors.New("invalid volume tag or asset name")
	ErrInvalidInput        = errors.New("invalid input")
)

// AlreadyExistsError wraps ErrAlreadyExists with metadata of the committed
// asset so callers (S7) can inspect size without an extra Head round-trip.
type AlreadyExistsError struct {
	Existing AssetInfo
}

func (e *AlreadyExistsError) Error() string {
	return fmt.Sprintf("%s: %s/%s (size=%d)", ErrAlreadyExists, e.Existing.VolumeTag, e.Existing.Name, e.Existing.Size)
}

func (e *AlreadyExistsError) Unwrap() error {
	return ErrAlreadyExists
}

// StatusError captures bounded HTTP status context for diagnostics.
type StatusError struct {
	StatusCode int
	Message    string
	Err        error
}

func (e *StatusError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("http %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("http %d", e.StatusCode)
}

func (e *StatusError) Unwrap() error {
	return e.Err
}
