package manifest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
)

// InitVault creates the immutable meta-vault release with vault.json and
// keycheck.enc (binding SHA-256(raw vault.json) under S2 PurposeMeta).
func InitVault(ctx context.Context, store storage.BlobStore, passphrase []byte, params crypto.KDFParams) (VaultHeader, *crypto.Keyring, error) {
	// Refuse overwriting an existing vault.
	if _, err := store.Head(ctx, VaultTag, VaultFile); err == nil {
		return VaultHeader{}, nil, ErrVaultAlreadyExists
	} else if !errors.Is(err, storage.ErrNotFound) {
		return VaultHeader{}, nil, err
	}

	salt := params.Salt
	if len(salt) == 0 {
		var err error
		salt, err = crypto.GenerateSalt()
		if err != nil {
			return VaultHeader{}, nil, err
		}
		params.Salt = salt
	}
	if err := params.Validate(); err != nil {
		return VaultHeader{}, nil, err
	}
	var vid [16]byte
	if _, err := rand.Read(vid[:]); err != nil {
		return VaultHeader{}, nil, err
	}

	vh := VaultHeader{
		Magic:   VaultMagic,
		Version: VaultVersion,
		VaultID: hex.EncodeToString(vid[:]),
		KDF: KDFSpec{
			Algo:      "argon2id",
			SaltB64:   base64.StdEncoding.EncodeToString(salt),
			MemoryKiB: params.MemoryKiB,
			Time:      params.Time,
			Threads:   params.Threads,
		},
		ChunkAlgo: pack.ChunkAlgoFixed64MPack,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	rawJSON, err := json.MarshalIndent(vh, "", "  ")
	if err != nil {
		return VaultHeader{}, nil, err
	}

	masterKey, err := crypto.DeriveMasterKey(config.NewSecret(string(passphrase)), params)
	if err != nil {
		return VaultHeader{}, nil, err
	}
	kr, err := crypto.NewKeyring(1, masterKey, salt)
	clear(masterKey[:])
	if err != nil {
		return VaultHeader{}, nil, err
	}

	sum := sha256.Sum256(rawJSON)
	keycheckEnc, err := EncryptMetaBlob(kr, "vault", KeyCheckFile, sum[:])
	if err != nil {
		kr.Close()
		return VaultHeader{}, nil, err
	}

	if _, err := store.EnsureVolume(ctx, VaultTag); err != nil {
		kr.Close()
		return VaultHeader{}, nil, err
	}
	if _, err := store.Put(ctx, VaultTag, VaultFile, bytes.NewReader(rawJSON), storage.PutOptions{
		Size:        int64(len(rawJSON)),
		ContentType: "application/json",
	}); err != nil {
		kr.Close()
		return VaultHeader{}, nil, err
	}
	if _, err := store.Put(ctx, VaultTag, KeyCheckFile, bytes.NewReader(keycheckEnc), storage.PutOptions{
		Size:        int64(len(keycheckEnc)),
		ContentType: "application/octet-stream",
	}); err != nil {
		kr.Close()
		return VaultHeader{}, nil, err
	}
	return vh, kr, nil
}

// OpenVault fetches meta-vault/vault.json, validates KDF bounds BEFORE running
// Argon2id (anti-downgrade & anti-DoS), derives the Keyring, and verifies
// keycheck.enc against SHA-256(raw vault.json) in constant time.
func OpenVault(ctx context.Context, store storage.BlobStore, passphrase []byte) (VaultHeader, *crypto.Keyring, error) {
	rc, _, err := store.Get(ctx, VaultTag, VaultFile)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return VaultHeader{}, nil, ErrVaultNotInitialized
		}
		return VaultHeader{}, nil, err
	}
	rawJSON, err := io.ReadAll(io.LimitReader(rc, 64*1024+1))
	_ = rc.Close()
	if err != nil {
		return VaultHeader{}, nil, err
	}
	if len(rawJSON) > 64*1024 {
		return VaultHeader{}, nil, fmt.Errorf("%w: vault.json exceeds 64 KiB", ErrVaultTampered)
	}

	var vh VaultHeader
	if err := json.Unmarshal(rawJSON, &vh); err != nil {
		return VaultHeader{}, nil, fmt.Errorf("%w: invalid vault.json: %v", ErrVaultTampered, err)
	}
	if vh.Magic != VaultMagic || vh.Version != VaultVersion {
		return VaultHeader{}, nil, fmt.Errorf("%w: bad magic %q or version %d", ErrVaultTampered, vh.Magic, vh.Version)
	}
	if vh.KDF.Algo != "argon2id" {
		return VaultHeader{}, nil, fmt.Errorf("%w: unsupported kdf algo %q", ErrVaultTampered, vh.KDF.Algo)
	}
	salt, err := base64.StdEncoding.DecodeString(vh.KDF.SaltB64)
	if err != nil || len(salt) != crypto.SaltSize {
		return VaultHeader{}, nil, fmt.Errorf("%w: invalid salt", ErrVaultTampered)
	}
	params := crypto.KDFParams{
		Time:      vh.KDF.Time,
		MemoryKiB: vh.KDF.MemoryKiB,
		Threads:   vh.KDF.Threads,
		Salt:      salt,
	}
	if err := params.Validate(); err != nil {
		return VaultHeader{}, nil, fmt.Errorf("%w: %v", ErrVaultTampered, err)
	}

	masterKey, err := crypto.DeriveMasterKey(config.NewSecret(string(passphrase)), params)
	if err != nil {
		return VaultHeader{}, nil, err
	}
	kr, err := crypto.NewKeyring(1, masterKey, salt)
	clear(masterKey[:])
	if err != nil {
		return VaultHeader{}, nil, err
	}

	krc, _, err := store.Get(ctx, VaultTag, KeyCheckFile)
	if err != nil {
		kr.Close()
		return VaultHeader{}, nil, fmt.Errorf("%w: missing keycheck.enc: %v", ErrVaultTampered, err)
	}
	keycheckEnc, err := io.ReadAll(io.LimitReader(krc, 64*1024+1))
	_ = krc.Close()
	if err != nil {
		kr.Close()
		return VaultHeader{}, nil, err
	}

	plain, err := DecryptMetaBlob(kr, "vault", KeyCheckFile, keycheckEnc, 1024)
	if err != nil {
		kr.Close()
		return VaultHeader{}, nil, err
	}
	want := sha256.Sum256(rawJSON)
	if len(plain) != len(want) || subtle.ConstantTimeCompare(plain, want[:]) != 1 {
		kr.Close()
		return VaultHeader{}, nil, fmt.Errorf("%w: keycheck hash mismatch (vault.json modified)", ErrVaultTampered)
	}
	return vh, kr, nil
}

// VaultHeaderStateKey is the meta_state key storing verified non-secret vault.json.
const VaultHeaderStateKey = "vault_header_json"

// DeriveKeyringFromHeader validates KDF bounds on a cached VaultHeader and
// derives the S2 Keyring offline without contacting the remote store.
func DeriveKeyringFromHeader(vh VaultHeader, passphrase []byte) (*crypto.Keyring, error) {
	if vh.Magic != VaultMagic || vh.Version != VaultVersion {
		return nil, fmt.Errorf("%w: bad magic %q or version %d", ErrVaultTampered, vh.Magic, vh.Version)
	}
	if vh.KDF.Algo != "argon2id" {
		return nil, fmt.Errorf("%w: unsupported kdf algo %q", ErrVaultTampered, vh.KDF.Algo)
	}
	salt, err := base64.StdEncoding.DecodeString(vh.KDF.SaltB64)
	if err != nil || len(salt) != crypto.SaltSize {
		return nil, fmt.Errorf("%w: invalid salt", ErrVaultTampered)
	}
	params := crypto.KDFParams{
		Time:      vh.KDF.Time,
		MemoryKiB: vh.KDF.MemoryKiB,
		Threads:   vh.KDF.Threads,
		Salt:      salt,
	}
	if err := params.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrVaultTampered, err)
	}
	masterKey, err := crypto.DeriveMasterKey(config.NewSecret(string(passphrase)), params)
	if err != nil {
		return nil, err
	}
	kr, err := crypto.NewKeyring(1, masterKey, salt)
	clear(masterKey[:])
	if err != nil {
		return nil, err
	}
	return kr, nil
}
