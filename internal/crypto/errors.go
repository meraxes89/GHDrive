package crypto

import "errors"

// Sentinel errors returned by S2 crypto operations.
var (
	ErrInvalidHeader    = errors.New("invalid blob header")
	ErrUnsupportedFlags = errors.New("unsupported header flags")
	ErrUnknownEpoch     = errors.New("unknown key epoch")
	ErrAuthFailed       = errors.New("authentication failed")
	ErrTruncated        = errors.New("truncated encrypted stream")
	ErrTrailingData     = errors.New("unexpected trailing data after final frame")
	ErrInvalidKDFParams = errors.New("invalid kdf parameters")
	ErrInvalidKey       = errors.New("invalid key")
	ErrInvalidSalt      = errors.New("invalid salt")
	ErrInvalidRange     = errors.New("invalid byte range")
)
