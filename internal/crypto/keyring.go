package crypto

import (
	"crypto/sha256"
	"fmt"
	"io"
	"sync"

	"golang.org/x/crypto/hkdf"
)

const (
	infoKEKWrap  = "ghdrive/v1/kek-wrap"
	infoMetaAEAD = "ghdrive/v1/meta-aead"
	infoHashKey  = "ghdrive/v1/hash-dedup"
	infoIDKey    = "ghdrive/v1/context-id"
)

// KeyPurpose separates data-plane DEK wrapping from control-plane DEK wrapping.
// The purpose byte is included in WrapAAD so a blob encrypted for one plane
// can never be unwrapped under the other.
type KeyPurpose uint8

const (
	PurposeData KeyPurpose = 0x01 // WrapKey (data chunks & packfiles)
	PurposeMeta KeyPurpose = 0x02 // MetaKey (evt_* / snap_* control-plane blobs)
)

// EpochKeys holds domain-separated HKDF-SHA256 subkeys derived from one epoch's Master Key.
type EpochKeys struct {
	Epoch     uint32
	masterKey [MasterKeySize]byte
	WrapKey   [32]byte
	MetaKey   [32]byte
	HashKey   [32]byte
	IDKey     [32]byte
}

func (k *EpochKeys) zero() {
	clear(k.masterKey[:])
	clear(k.WrapKey[:])
	clear(k.MetaKey[:])
	clear(k.HashKey[:])
	clear(k.IDKey[:])
}

func (k *EpochKeys) wrapKeyFor(purpose KeyPurpose) ([32]byte, error) {
	switch purpose {
	case PurposeData:
		return k.WrapKey, nil
	case PurposeMeta:
		return k.MetaKey, nil
	default:
		return [32]byte{}, fmt.Errorf("%w: unknown key purpose %d", ErrInvalidKey, purpose)
	}
}

// Keyring manages one or more key epochs for encryption and decryption.
// It is safe for concurrent use by multiple goroutines.
type Keyring struct {
	mu           sync.RWMutex
	currentEpoch uint32
	epochs       map[uint32]*EpochKeys
	closed       bool
}

// NewKeyring creates a Keyring seeded with initialEpoch (must be >= 1).
func NewKeyring(initialEpoch uint32, masterKey [MasterKeySize]byte, salt []byte) (*Keyring, error) {
	kr := &Keyring{
		epochs: make(map[uint32]*EpochKeys),
	}
	if err := kr.AddEpoch(initialEpoch, masterKey, salt, true); err != nil {
		return nil, err
	}
	return kr, nil
}

// AddEpoch derives HKDF-SHA256 domain subkeys for epoch and registers it.
// If makeCurrent is true, EncryptWriter uses this epoch for new blobs.
func (kr *Keyring) AddEpoch(epoch uint32, masterKey [MasterKeySize]byte, salt []byte, makeCurrent bool) error {
	if epoch == 0 {
		return fmt.Errorf("%w: epoch must be >= 1", ErrUnknownEpoch)
	}
	if len(salt) != SaltSize || isAllZero(salt) {
		return fmt.Errorf("%w: salt must be %d non-zero bytes", ErrInvalidSalt, SaltSize)
	}
	if isAllZero(masterKey[:]) {
		return fmt.Errorf("%w: master key must not be all zeros", ErrInvalidKey)
	}

	ek := &EpochKeys{
		Epoch:     epoch,
		masterKey: masterKey,
	}
	var err error
	if ek.WrapKey, err = deriveSubkey(masterKey[:], salt, infoKEKWrap); err != nil {
		ek.zero()
		return err
	}
	if ek.MetaKey, err = deriveSubkey(masterKey[:], salt, infoMetaAEAD); err != nil {
		ek.zero()
		return err
	}
	if ek.HashKey, err = deriveSubkey(masterKey[:], salt, infoHashKey); err != nil {
		ek.zero()
		return err
	}
	if ek.IDKey, err = deriveSubkey(masterKey[:], salt, infoIDKey); err != nil {
		ek.zero()
		return err
	}

	kr.mu.Lock()
	defer kr.mu.Unlock()
	if kr.closed {
		ek.zero()
		return fmt.Errorf("%w: keyring is closed", ErrInvalidKey)
	}
	if old, exists := kr.epochs[epoch]; exists {
		old.zero()
	}
	kr.epochs[epoch] = ek
	if makeCurrent || kr.currentEpoch == 0 {
		kr.currentEpoch = epoch
	}
	return nil
}

// Current returns the active EpochKeys used for new encryptions.
func (kr *Keyring) Current() (*EpochKeys, error) {
	kr.mu.RLock()
	defer kr.mu.RUnlock()
	if kr.closed {
		return nil, fmt.Errorf("%w: keyring is closed", ErrInvalidKey)
	}
	ek, ok := kr.epochs[kr.currentEpoch]
	if !ok {
		return nil, fmt.Errorf("%w: epoch %d", ErrUnknownEpoch, kr.currentEpoch)
	}
	return ek, nil
}

// Epoch returns the EpochKeys for a specific key epoch.
func (kr *Keyring) Epoch(epoch uint32) (*EpochKeys, error) {
	kr.mu.RLock()
	defer kr.mu.RUnlock()
	if kr.closed {
		return nil, fmt.Errorf("%w: keyring is closed", ErrInvalidKey)
	}
	ek, ok := kr.epochs[epoch]
	if !ok {
		return nil, fmt.Errorf("%w: epoch %d", ErrUnknownEpoch, epoch)
	}
	return ek, nil
}

// Close wipes all master and derived subkeys in memory.
func (kr *Keyring) Close() {
	kr.mu.Lock()
	defer kr.mu.Unlock()
	if kr.closed {
		return
	}
	for id, ek := range kr.epochs {
		ek.zero()
		delete(kr.epochs, id)
	}
	kr.currentEpoch = 0
	kr.closed = true
}

func deriveSubkey(ikm, salt []byte, info string) ([32]byte, error) {
	var key [32]byte
	r := hkdf.New(sha256.New, ikm, salt, []byte(info))
	if _, err := io.ReadFull(r, key[:]); err != nil {
		return key, fmt.Errorf("hkdf derive %q: %w", info, err)
	}
	return key, nil
}
