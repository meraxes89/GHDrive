package crypto

import (
	"fmt"
	"io"

	"github.com/zeebo/blake3"
)

// HashReader computes the streaming keyed BLAKE3-256 digest of r and returns
// the 32-byte digest and total byte count read.
func HashReader(hashKey [32]byte, r io.Reader) ([32]byte, int64, error) {
	var digest [32]byte
	h, err := blake3.NewKeyed(hashKey[:])
	if err != nil {
		return digest, 0, fmt.Errorf("%w: init keyed blake3: %v", ErrInvalidKey, err)
	}
	n, err := io.Copy(h, r)
	if err != nil {
		return digest, n, err
	}
	h.Sum(digest[:0])
	return digest, n, nil
}

// HashBytes computes the keyed BLAKE3-256 digest of data.
func HashBytes(hashKey [32]byte, data []byte) [32]byte {
	var digest [32]byte
	h, err := blake3.NewKeyed(hashKey[:])
	if err != nil {
		// unreachable for fixed 32-byte key
		panic(err)
	}
	_, _ = h.Write(data)
	h.Sum(digest[:0])
	return digest
}

// MetaContextID derives a deterministic 32-byte ContextID for control-plane
// blobs (evt_*, snap_*, vault metadata) using keyed BLAKE3.
func MetaContextID(idKey [32]byte, domain, name string) [32]byte {
	var digest [32]byte
	h, err := blake3.NewKeyed(idKey[:])
	if err != nil {
		panic(err)
	}
	_, _ = h.Write([]byte(domain))
	_, _ = h.Write([]byte{0x00})
	_, _ = h.Write([]byte(name))
	h.Sum(digest[:0])
	return digest
}
