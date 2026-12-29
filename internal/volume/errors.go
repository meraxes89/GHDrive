package volume

import "errors"

var (
	// ErrGCBlocked indicates GC refused to run due to pending outbox or quarantined events.
	ErrGCBlocked = errors.New("volume: GC blocked by safety check")

	// ErrUnsafeGrace indicates a grace period below MinSafeGrace without UnsafeZeroGrace.
	ErrUnsafeGrace = errors.New("volume: grace period below safe minimum")

	// ErrVolumeSeqOverflow indicates volume sequence exceeded 99,999.
	ErrVolumeSeqOverflow = errors.New("volume: volume sequence overflow (>99999)")

	// ErrAuditFailed indicates fsck encountered one or more critical findings.
	ErrAuditFailed = errors.New("volume: integrity audit failed")

	// ErrInvalidConfig indicates invalid allocator or GC configuration.
	ErrInvalidConfig = errors.New("volume: invalid configuration")
)
