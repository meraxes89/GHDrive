package pack

import "errors"

var (
	// ErrInvalidSize indicates a negative, overflowing, or mismatched byte size.
	ErrInvalidSize = errors.New("pack: invalid size")

	// ErrInvalidOptions indicates an invalid Options configuration.
	ErrInvalidOptions = errors.New("pack: invalid options")

	// ErrEntryTooLarge indicates an entry cannot fit within MaxPackSize or is
	// at/above StandaloneThreshold when passed to Packer.Add.
	ErrEntryTooLarge = errors.New("pack: entry too large for packer")

	// ErrPackFull indicates the current pack must be flushed before adding more entries.
	ErrPackFull = errors.New("pack: pack is full")

	// ErrPackClosed indicates an operation was attempted on a closed Packer or PackResult.
	ErrPackClosed = errors.New("pack: pack is closed")

	// ErrHashMismatch indicates computed keyed BLAKE3-256 did not match expected digest.
	ErrHashMismatch = errors.New("pack: content hash mismatch")

	// ErrBadFooter indicates a missing, malformed, or out-of-bounds GHPK v1 footer.
	ErrBadFooter = errors.New("pack: invalid footer")

	// ErrInvalidRef indicates a BlobRef has invalid offset or length bounds.
	ErrInvalidRef = errors.New("pack: invalid blob ref")
)
