package config

import "errors"

// Sentinel errors exposed by S1 so higher layers (S8 CLI) can map failures
// to predictable exit codes and user-facing messages.
var (
	ErrEnvFileNotFound      = errors.New("env file not found")
	ErrMissingRequired      = errors.New("missing required configuration")
	ErrInvalidRepo          = errors.New("invalid repository coordinate")
	ErrInvalidDeviceID      = errors.New("invalid device id")
	ErrInvalidURL           = errors.New("invalid url")
	ErrInvalidSize          = errors.New("invalid byte size")
	ErrInvalidRange         = errors.New("value out of allowed range")
	ErrAmbiguousSecret      = errors.New("ambiguous secret source")
	ErrInsecurePermissions  = errors.New("insecure file permissions")
	ErrInvalidIgnorePattern = errors.New("invalid ignore pattern")
)
