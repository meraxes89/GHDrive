package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/storage"
	"github.com/meraxes89/GHDrive/internal/volume"
)

// Deterministic CLI exit codes.
const (
	ExitOK              = 0
	ExitRuntime         = 1
	ExitUsageConfigAuth = 2
	ExitConflictBlocked = 3
	ExitIntegrity       = 4
	ExitNotFound        = 5
	ExitLimitReached    = 6
	ExitInterrupted     = 130
)

// ErrVaultMismatch indicates the local SQLite index belongs to a different vault_id.
var ErrVaultMismatch = errors.New("cli: local index vault_id does not match remote vault")

type codedError struct {
	code      int
	kind      string
	retryable bool
	err       error
}

func (e *codedError) Error() string { return e.err.Error() }
func (e *codedError) Unwrap() error { return e.err }

func usageErr(format string, args ...any) error {
	return &codedError{code: ExitUsageConfigAuth, kind: "usage_config_auth", err: fmt.Errorf(format, args...)}
}

func conflictErr(format string, args ...any) error {
	return &codedError{code: ExitConflictBlocked, kind: "conflict_blocked", err: fmt.Errorf(format, args...)}
}

func integrityErr(format string, args ...any) error {
	return &codedError{code: ExitIntegrity, kind: "integrity", err: fmt.Errorf(format, args...)}
}

func notFoundErr(format string, args ...any) error {
	return &codedError{code: ExitNotFound, kind: "not_found", err: fmt.Errorf(format, args...)}
}

func classifyError(err error) (code int, kind string, retryable bool) {
	if err == nil {
		return ExitOK, "ok", false
	}
	var ce *codedError
	if errors.As(err, &ce) {
		return ce.code, ce.kind, ce.retryable
	}
	switch {
	case errors.Is(err, context.Canceled):
		return ExitInterrupted, "interrupted", false

	// Exit 6 — clean transfer quota cutoff (resumable).
	case errors.Is(err, engine.ErrMaxTransferReached):
		return ExitLimitReached, "limit_reached", true

	// Exit 5 — not found.
	case errors.Is(err, storage.ErrNotFound):
		return ExitNotFound, "not_found", false

	// Exit 4 — integrity / verification failure.
	case errors.Is(err, manifest.ErrVaultTampered),
		errors.Is(err, manifest.ErrCorruptEvent),
		errors.Is(err, engine.ErrCorruptData),
		errors.Is(err, engine.ErrBlobSizeMismatch):
		return ExitIntegrity, "integrity", false

	// Exit 3 — conflict / safety gate blocked.
	case errors.Is(err, manifest.ErrVaultNotInitialized),
		errors.Is(err, manifest.ErrVaultAlreadyExists),
		errors.Is(err, ErrVaultMismatch),
		errors.Is(err, manifest.ErrSchemaVersion),
		errors.Is(err, manifest.ErrClockSkew),
		errors.Is(err, manifest.ErrHLCOverflow),
		errors.Is(err, manifest.ErrPathConflict),
		errors.Is(err, manifest.ErrOutboxNotEmpty),
		errors.Is(err, volume.ErrGCBlocked),
		errors.Is(err, volume.ErrUnsafeGrace),
		errors.Is(err, storage.ErrVolumeNotEmpty),
		errors.Is(err, engine.ErrDeleteAborted),
		errors.Is(err, engine.ErrOutboxBlobRetired),
		errors.Is(err, engine.ErrTreeConflict),
		errors.Is(err, engine.ErrCaseCollision),
		errors.Is(err, engine.ErrSymlinkEscape),
		errors.Is(err, engine.ErrSourceMutated):
		return ExitConflictBlocked, "conflict_blocked", false

	// Exit 2 — usage / config / auth.
	case errors.Is(err, config.ErrEnvFileNotFound),
		errors.Is(err, config.ErrMissingRequired),
		errors.Is(err, config.ErrInvalidRepo),
		errors.Is(err, config.ErrInvalidDeviceID),
		errors.Is(err, config.ErrInvalidURL),
		errors.Is(err, config.ErrInvalidSize),
		errors.Is(err, config.ErrInvalidRange),
		errors.Is(err, config.ErrAmbiguousSecret),
		errors.Is(err, config.ErrInsecurePermissions),
		errors.Is(err, config.ErrInvalidIgnorePattern),
		errors.Is(err, storage.ErrUnauthorized),
		errors.Is(err, crypto.ErrAuthFailed),
		errors.Is(err, storage.ErrInvalidInput),
		errors.Is(err, storage.ErrInvalidName),
		errors.Is(err, manifest.ErrInvalidPath),
		errors.Is(err, manifest.ErrInvalidOp),
		errors.Is(err, engine.ErrInvalidConfig),
		errors.Is(err, engine.ErrNotAFile):
		return ExitUsageConfigAuth, "usage_config_auth", false

	// Retryable exit 1.
	case errors.Is(err, storage.ErrRateLimited),
		errors.Is(err, storage.ErrUploadInProgress),
		errors.Is(err, manifest.ErrLockBusy),
		errors.Is(err, engine.ErrCommitBackpressure):
		return ExitRuntime, "runtime", true

	default:
		return ExitRuntime, "runtime", false
	}
}
