package crypto

import (
	"crypto/rand"
	"fmt"

	"golang.org/x/crypto/chacha20poly1305"
)

// generateDEK returns a fresh 32-byte random Data Encryption Key.
func generateDEK() ([DEKSize]byte, error) {
	var dek [DEKSize]byte
	if _, err := rand.Read(dek[:]); err != nil {
		return dek, fmt.Errorf("generate DEK: %w", err)
	}
	return dek, nil
}

// generateNoncePrefix returns a fresh 16-byte random frame nonce prefix.
func generateNoncePrefix() ([NoncePrefixSize]byte, error) {
	var prefix [NoncePrefixSize]byte
	if _, err := rand.Read(prefix[:]); err != nil {
		return prefix, fmt.Errorf("generate nonce prefix: %w", err)
	}
	return prefix, nil
}

// wrapDEK encrypts dek with wrapKey using XChaCha20-Poly1305 and binds
// purpose, contextID, and the immutable fields of rawHeader as AAD.
func wrapDEK(
	wrapKey [32]byte,
	dek [DEKSize]byte,
	purpose KeyPurpose,
	contextID [32]byte,
	rawHeader [HeaderSize]byte,
) (nonce [WrapNonceSize]byte, wrapped [WrappedDEKSize]byte, err error) {
	aead, err := chacha20poly1305.NewX(wrapKey[:])
	if err != nil {
		return nonce, wrapped, fmt.Errorf("%w: init wrap aead: %v", ErrInvalidKey, err)
	}
	if _, err := rand.Read(nonce[:]); err != nil {
		return nonce, wrapped, fmt.Errorf("generate wrap nonce: %w", err)
	}
	aad := buildWrapAAD(purpose, contextID, rawHeader)
	ct := aead.Seal(wrapped[:0], nonce[:], dek[:], aad)
	if len(ct) != WrappedDEKSize {
		return nonce, wrapped, fmt.Errorf("%w: unexpected wrapped DEK length %d", ErrInvalidHeader, len(ct))
	}
	return nonce, wrapped, nil
}

// unwrapDEK authenticates and decrypts the header's WrappedDEK.
func unwrapDEK(
	wrapKey [32]byte,
	hdr Header,
	purpose KeyPurpose,
	contextID [32]byte,
) ([DEKSize]byte, error) {
	var dek [DEKSize]byte
	aead, err := chacha20poly1305.NewX(wrapKey[:])
	if err != nil {
		return dek, fmt.Errorf("%w: init unwrap aead: %v", ErrInvalidKey, err)
	}
	aad := buildWrapAAD(purpose, contextID, hdr.raw)
	plain, err := aead.Open(dek[:0], hdr.WrapNonce[:], hdr.WrappedDEK[:], aad)
	if err != nil {
		return [DEKSize]byte{}, fmt.Errorf("%w: unwrap DEK", ErrAuthFailed)
	}
	if len(plain) != DEKSize {
		clear(dek[:])
		return [DEKSize]byte{}, fmt.Errorf("%w: unexpected DEK length %d", ErrAuthFailed, len(plain))
	}
	return dek, nil
}
