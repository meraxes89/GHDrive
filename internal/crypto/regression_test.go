package crypto

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/meraxes89/GHDrive/internal/config"
)

// TestRegression_TamperMatrix verifies that flipping a single bit in any
// critical header or frame field fails authentication and emits zero bytes.
func TestRegression_TamperMatrix(t *testing.T) {
	kr := testKeyring(t)
	ek, _ := kr.Current()

	const fs = MinFrameSize
	plain := bytes.Repeat([]byte("A"), fs+100)
	ctxID := HashBytes(ek.HashKey, plain)
	orig := encryptBytes(t, kr, PurposeData, ctxID, fs, plain, true)

	cases := []struct {
		name    string
		offset  int
		mask    byte
		wantErr error
	}{
		{"magic", 0, 0x01, ErrInvalidHeader},
		{"version", 4, 0x01, ErrInvalidHeader},
		{"suite", 5, 0x01, ErrInvalidHeader},
		{"flags", 6, 0x01, ErrUnsupportedFlags},
		{"reserved", 7, 0x01, ErrInvalidHeader},
		{"frame_size", 8, 0x01, ErrAuthFailed},
		{"wrap_nonce", 12, 0x01, ErrAuthFailed},
		{"wrapped_dek", 36, 0x01, ErrAuthFailed},
		{"nonce_prefix", 84, 0x01, ErrAuthFailed},
		{"plaintext_len", 100, 0x01, ErrAuthFailed},
		{"key_epoch_zero", 108, 0x01, ErrInvalidHeader},
		{"key_epoch_unknown", 108, 0x02, ErrUnknownEpoch},
		{"frame0_header", HeaderSize, 0x01, ErrAuthFailed},
		{"frame0_ciphertext", HeaderSize + FrameHeaderSize + 10, 0x01, ErrAuthFailed},
		{"frame0_tag", HeaderSize + FrameHeaderSize + fs + 1, 0x01, ErrAuthFailed},
	}

	for _, tc := range cases {
		tampered := make([]byte, len(orig))
		copy(tampered, orig)
		tampered[tc.offset] ^= tc.mask

		got, err := decryptBytes(t, kr, PurposeData, ctxID, tampered)
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("%s: got err=%v, want %v", tc.name, err, tc.wantErr)
		}
		if tc.offset < HeaderSize+FrameHeaderSize+fs+TagSize && len(got) != 0 {
			t.Errorf("%s: emitted %d unverified plaintext bytes!", tc.name, len(got))
		}
	}
}

// TestRegression_FrameReorderAndCrossBlobSplice ensures swapping frames or
// splicing a frame from another blob is always rejected with ErrAuthFailed.
func TestRegression_FrameReorderAndCrossBlobSplice(t *testing.T) {
	kr := testKeyring(t)
	ek, _ := kr.Current()

	const fs = MinFrameSize
	stride := int(EncFrameStride(fs))

	plainA := bytes.Repeat([]byte("A"), 2*fs)
	ctxA := HashBytes(ek.HashKey, plainA)
	encA := encryptBytes(t, kr, PurposeData, ctxA, fs, plainA, true)

	// Swap frame 0 and frame 1.
	reordered := make([]byte, len(encA))
	copy(reordered[:HeaderSize], encA[:HeaderSize])
	copy(reordered[HeaderSize:HeaderSize+stride], encA[HeaderSize+stride:])
	copy(reordered[HeaderSize+stride:], encA[HeaderSize:HeaderSize+stride])
	if _, err := decryptBytes(t, kr, PurposeData, ctxA, reordered); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("frame reorder: expected ErrAuthFailed, got %v", err)
	}

	// Splice frame 0 from Blob B into Blob A.
	plainB := bytes.Repeat([]byte("B"), 2*fs)
	ctxB := HashBytes(ek.HashKey, plainB)
	encB := encryptBytes(t, kr, PurposeData, ctxB, fs, plainB, true)
	spliced := make([]byte, len(encA))
	copy(spliced, encA)
	copy(spliced[HeaderSize:HeaderSize+stride], encB[HeaderSize:HeaderSize+stride])
	if _, err := decryptBytes(t, kr, PurposeData, ctxA, spliced); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("cross-blob splice: expected ErrAuthFailed, got %v", err)
	}
}

// TestRegression_TruncationAndTrailingData verifies exact stream termination.
func TestRegression_TruncationAndTrailingData(t *testing.T) {
	kr := testKeyring(t)
	ek, _ := kr.Current()

	const fs = MinFrameSize
	plain := bytes.Repeat([]byte("Z"), 2*fs)
	ctxID := HashBytes(ek.HashKey, plain)
	enc := encryptBytes(t, kr, PurposeData, ctxID, fs, plain, true)

	// Drop last frame entirely.
	trunc := enc[:HeaderSize+int(EncFrameStride(fs))]
	if _, err := decryptBytes(t, kr, PurposeData, ctxID, trunc); !errors.Is(err, ErrTruncated) {
		t.Fatalf("dropped final frame: expected ErrTruncated, got %v", err)
	}

	// Truncate mid-header.
	if _, err := decryptBytes(t, kr, PurposeData, ctxID, enc[:40]); !errors.Is(err, ErrTruncated) {
		t.Fatalf("truncated header: expected ErrTruncated, got %v", err)
	}

	// Append 1 trailing byte after final frame.
	trailing := append(append([]byte{}, enc...), 0x00)
	if _, err := decryptBytes(t, kr, PurposeData, ctxID, trailing); !errors.Is(err, ErrTrailingData) {
		t.Fatalf("trailing byte: expected ErrTrailingData, got %v", err)
	}
}

// TestRegression_PurposeDomainSeparation ensures data-plane blobs cannot be
// unwrapped as control-plane blobs (and vice versa).
func TestRegression_PurposeDomainSeparation(t *testing.T) {
	kr := testKeyring(t)
	ek, _ := kr.Current()

	plain := []byte("secret control plane manifest")
	ctxID := MetaContextID(ek.IDKey, "evt", "evt_1.enc")
	enc := encryptBytes(t, kr, PurposeMeta, ctxID, MinFrameSize, plain, true)

	if _, err := decryptBytes(t, kr, PurposeData, ctxID, enc); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("cross-purpose decrypt expected ErrAuthFailed, got %v", err)
	}
	got, err := decryptBytes(t, kr, PurposeMeta, ctxID, enc)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("matching purpose failed: err=%v", err)
	}
}

// TestRegression_MultiEpochKeyRotation verifies old blobs remain readable
// after registering a new current epoch in the Keyring.
func TestRegression_MultiEpochKeyRotation(t *testing.T) {
	kr := testKeyring(t)
	ek1, _ := kr.Current()
	plainOld := []byte("written under epoch 1")
	ctxOld := HashBytes(ek1.HashKey, plainOld)
	encOld := encryptBytes(t, kr, PurposeData, ctxOld, MinFrameSize, plainOld, true)

	// Register epoch 2 as current.
	salt2, _ := GenerateSalt()
	var mk2 [MasterKeySize]byte
	_, _ = rand.Read(mk2[:])
	if err := kr.AddEpoch(2, mk2, salt2, true); err != nil {
		t.Fatal(err)
	}
	ek2, _ := kr.Current()
	if ek2.Epoch != 2 {
		t.Fatalf("current epoch = %d, want 2", ek2.Epoch)
	}

	// Old epoch-1 blob still decrypts cleanly.
	gotOld, err := decryptBytes(t, kr, PurposeData, ctxOld, encOld)
	if err != nil || !bytes.Equal(gotOld, plainOld) {
		t.Fatalf("epoch-1 decrypt after rotation failed: err=%v", err)
	}

	// New blob uses epoch 2.
	plainNew := []byte("written under epoch 2")
	ctxNew := HashBytes(ek2.HashKey, plainNew)
	encNew := encryptBytes(t, kr, PurposeData, ctxNew, MinFrameSize, plainNew, true)
	hdr, err := DecodeHeader(bytes.NewReader(encNew))
	if err != nil || hdr.KeyEpoch != 2 {
		t.Fatalf("new blob epoch = %d err=%v, want 2", hdr.KeyEpoch, err)
	}
}

// TestRegression_KDFAntiDoSBounds locks Argon2id security floors and OOM ceilings.
func TestRegression_KDFAntiDoSBounds(t *testing.T) {
	salt, _ := GenerateSalt()
	bad := []KDFParams{
		{Time: 1, MemoryKiB: minKDFMemoryKiB, Threads: 1, Salt: salt},     // too low time
		{Time: 17, MemoryKiB: minKDFMemoryKiB, Threads: 1, Salt: salt},    // too high time
		{Time: 2, MemoryKiB: 16384, Threads: 1, Salt: salt},               // < 32 MiB
		{Time: 2, MemoryKiB: maxKDFMemoryKiB + 1, Threads: 1, Salt: salt}, // > 1 GiB
		{Time: 2, MemoryKiB: minKDFMemoryKiB, Threads: 0, Salt: salt},
		{Time: 2, MemoryKiB: minKDFMemoryKiB, Threads: 17, Salt: salt},
		{Time: 2, MemoryKiB: minKDFMemoryKiB, Threads: 1, Salt: make([]byte, 16)},
		{Time: 2, MemoryKiB: minKDFMemoryKiB, Threads: 1, Salt: make([]byte, SaltSize)},
	}
	for i, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("case %d: expected validation error for %+v", i, p)
		}
	}

	params := KDFParams{Time: 2, MemoryKiB: minKDFMemoryKiB, Threads: 1, Salt: salt}
	if _, err := DeriveMasterKey(config.NewSecret("   "), params); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("expected ErrInvalidKey for blank passphrase, got %v", err)
	}
}

// TestRegression_ClosedKeyringAndFrameRangeBounds verifies closed keyrings
// reject further use and FrameRangeFor rejects invalid inputs.
func TestRegression_ClosedKeyringAndFrameRangeBounds(t *testing.T) {
	kr := testKeyring(t)
	kr.Close()
	if _, err := kr.Current(); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("expected ErrInvalidKey on closed keyring, got %v", err)
	}

	if _, err := FrameRangeFor(-1, 10, DefaultFrameSize); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("negative offset expected ErrInvalidRange, got %v", err)
	}
	if _, err := FrameRangeFor(0, 0, DefaultFrameSize); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("zero length expected ErrInvalidRange, got %v", err)
	}

	// Ensure frameHeader bit-packing round-trips cleanly.
	for _, tc := range []struct {
		len   uint32
		final bool
	}{
		{0, true},
		{1, false},
		{DefaultFrameSize, false},
		{DefaultFrameSize, true},
	} {
		v := encodeFrameHeader(tc.len, tc.final)
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], v)
		gotLen, gotFinal := decodeFrameHeader(binary.LittleEndian.Uint32(buf[:]))
		if gotLen != tc.len || gotFinal != tc.final {
			t.Errorf("frameHeader(%d,%v) -> (%d,%v)", tc.len, tc.final, gotLen, gotFinal)
		}
	}
}
