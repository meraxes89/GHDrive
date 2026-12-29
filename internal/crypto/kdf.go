package crypto

import (
	"crypto/rand"
	"fmt"
	"strings"

	"github.com/meraxes89/GHDrive/internal/config"
	"golang.org/x/crypto/argon2"
)

const (
	SaltSize      = 32
	MasterKeySize = 32

	DefaultKDFTime      uint32 = 3
	DefaultKDFMemoryKiB uint32 = 65536 // 64 MiB
	DefaultKDFThreads   uint8  = 4

	minKDFTime      uint32 = 2
	maxKDFTime      uint32 = 16
	minKDFMemoryKiB uint32 = 32768   // 32 MiB
	maxKDFMemoryKiB uint32 = 1048576 // 1 GiB
	minKDFThreads   uint8  = 1
	maxKDFThreads   uint8  = 16
)

// KDFParams stores Argon2id parameters and vault salt. Safe to persist in vault
// metadata; Validate enforces security floors and anti-DoS memory/CPU ceilings.
type KDFParams struct {
	Time      uint32 `json:"time"`
	MemoryKiB uint32 `json:"memory_kib"`
	Threads   uint8  `json:"threads"`
	Salt      []byte `json:"salt"`
}

// DefaultKDFParams returns secure default Argon2id parameters with a freshly
// generated 32-byte cryptographic salt.
func DefaultKDFParams() (KDFParams, error) {
	salt, err := GenerateSalt()
	if err != nil {
		return KDFParams{}, err
	}
	return KDFParams{
		Time:      DefaultKDFTime,
		MemoryKiB: DefaultKDFMemoryKiB,
		Threads:   DefaultKDFThreads,
		Salt:      salt,
	}, nil
}

// GenerateSalt returns 32 random bytes from crypto/rand.
func GenerateSalt() ([]byte, error) {
	salt := make([]byte, SaltSize)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("generate salt: %w", err)
	}
	return salt, nil
}

// Validate enforces Argon2id security floors, anti-DoS ceilings, and salt checks.
func (p KDFParams) Validate() error {
	if p.Time < minKDFTime || p.Time > maxKDFTime {
		return fmt.Errorf("%w: time %d outside [%d, %d]", ErrInvalidKDFParams, p.Time, minKDFTime, maxKDFTime)
	}
	if p.MemoryKiB < minKDFMemoryKiB || p.MemoryKiB > maxKDFMemoryKiB {
		return fmt.Errorf("%w: memory_kib %d outside [%d, %d]", ErrInvalidKDFParams, p.MemoryKiB, minKDFMemoryKiB, maxKDFMemoryKiB)
	}
	if p.Threads < minKDFThreads || p.Threads > maxKDFThreads {
		return fmt.Errorf("%w: threads %d outside [%d, %d]", ErrInvalidKDFParams, p.Threads, minKDFThreads, maxKDFThreads)
	}
	if len(p.Salt) != SaltSize {
		return fmt.Errorf("%w: salt length %d (expected %d)", ErrInvalidSalt, len(p.Salt), SaltSize)
	}
	if isAllZero(p.Salt) {
		return fmt.Errorf("%w: salt must not be all zeros", ErrInvalidSalt)
	}
	return nil
}

// DeriveMasterKey derives a 32-byte Master Key from secret using Argon2id.
func DeriveMasterKey(secret config.Secret, params KDFParams) ([MasterKeySize]byte, error) {
	var out [MasterKeySize]byte
	if err := params.Validate(); err != nil {
		return out, err
	}
	raw := secret.Expose()
	if strings.TrimSpace(raw) == "" {
		return out, fmt.Errorf("%w: empty passphrase", ErrInvalidKey)
	}
	derived := argon2.IDKey([]byte(raw), params.Salt, params.Time, params.MemoryKiB, params.Threads, MasterKeySize)
	copy(out[:], derived)
	clear(derived)
	return out, nil
}

func isAllZero(b []byte) bool {
	var acc byte
	for _, v := range b {
		acc |= v
	}
	return acc == 0
}
