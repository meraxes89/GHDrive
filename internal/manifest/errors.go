package manifest

import "errors"

var (
	// ErrVaultNotInitialized indicates meta-vault/vault.json does not exist.
	ErrVaultNotInitialized = errors.New("manifest: vault not initialized")

	// ErrVaultAlreadyExists indicates InitVault was called on an initialized repo.
	ErrVaultAlreadyExists = errors.New("manifest: vault already exists")

	// ErrVaultTampered indicates keycheck.enc failed to verify raw vault.json bytes
	// or vault.json failed validation.
	ErrVaultTampered = errors.New("manifest: vault header tampered or invalid")

	// ErrSchemaVersion indicates an unsupported SQLite schema or GHM1 format version.
	ErrSchemaVersion = errors.New("manifest: unsupported schema or format version")

	// ErrCorruptEvent indicates a malformed GHM1 event or snapshot payload.
	ErrCorruptEvent = errors.New("manifest: corrupt event or snapshot")

	// ErrInvalidPath indicates an illegal logical path (empty, leading '/', '..', '\\', NUL).
	ErrInvalidPath = errors.New("manifest: invalid logical path")

	// ErrInvalidOp indicates an invalid event operation or invariant violation.
	ErrInvalidOp = errors.New("manifest: invalid operation")

	// ErrHLCOverflow indicates WallMS out of range or Logical uint16 saturation.
	ErrHLCOverflow = errors.New("manifest: HLC overflow")

	// ErrClockSkew indicates an event or local clock exceeds MaxClockDrift.
	ErrClockSkew = errors.New("manifest: clock skew exceeds limit")

	// ErrPathConflict indicates a file-vs-directory hierarchy collision.
	ErrPathConflict = errors.New("manifest: path hierarchy conflict")

	// ErrOutboxNotEmpty indicates Compact was called with pending local outbox events.
	ErrOutboxNotEmpty = errors.New("manifest: outbox must be empty before compact")

	// ErrLockBusy indicates another process holds manifest.lock.
	ErrLockBusy = errors.New("manifest: lock busy")
)
