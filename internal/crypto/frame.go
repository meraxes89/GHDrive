package crypto

import (
	"encoding/binary"
	"fmt"
	"io"
)

const (
	MagicBytes = "GHDR"

	FormatVersion uint8 = 0x01
	SuiteIDV1     uint8 = 0x01 // XChaCha20-Poly1305 + HKDF-SHA256 + BLAKE3

	HeaderSize          = 112
	FrameHeaderSize     = 4
	TagSize             = 16
	DEKSize             = 32
	WrapNonceSize       = 24
	WrappedDEKSize      = DEKSize + TagSize // 48
	NoncePrefixSize     = 16
	FrameNonceSize      = 24 // 16-byte prefix + 8-byte uint64 frameIdx
	DefaultFrameSize    = 4 * 1024 * 1024
	MinFrameSize        = 64 * 1024        // 64 KiB
	MaxFrameSize        = 16 * 1024 * 1024 // 16 MiB
	UnknownPlaintextLen = ^uint64(0)       // 0xFFFFFFFFFFFFFFFF

	frameFinalMask  uint32 = 1 << 31
	frameLengthMask uint32 = frameFinalMask - 1

	wrapAADDomain = "ghdrive/v1/dek-wrap"
)

// Header is the decoded 112-byte self-describing blob header.
type Header struct {
	Version      uint8
	SuiteID      uint8
	Flags        uint8
	FrameSize    uint32
	WrapNonce    [WrapNonceSize]byte
	WrappedDEK   [WrappedDEKSize]byte
	NoncePrefix  [NoncePrefixSize]byte
	PlaintextLen uint64
	KeyEpoch     uint32

	// raw retains the exact encoded 112-byte header for AAD binding.
	raw [HeaderSize]byte
}

// Encode serializes h into its canonical 112-byte little-endian representation
// and caches the raw bytes in h.raw for AAD binding.
func (h *Header) Encode() ([HeaderSize]byte, error) {
	if err := h.validateFields(); err != nil {
		return [HeaderSize]byte{}, err
	}
	var raw [HeaderSize]byte
	copy(raw[0:4], MagicBytes)
	raw[4] = h.Version
	raw[5] = h.SuiteID
	raw[6] = h.Flags
	raw[7] = 0x00 // Reserved
	binary.LittleEndian.PutUint32(raw[8:12], h.FrameSize)
	copy(raw[12:36], h.WrapNonce[:])
	copy(raw[36:84], h.WrappedDEK[:])
	copy(raw[84:100], h.NoncePrefix[:])
	binary.LittleEndian.PutUint64(raw[100:108], h.PlaintextLen)
	binary.LittleEndian.PutUint32(raw[108:112], h.KeyEpoch)
	h.raw = raw
	return raw, nil
}

// DecodeHeader reads and validates a 112-byte blob header from r.
func DecodeHeader(r io.Reader) (Header, error) {
	var raw [HeaderSize]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return Header{}, fmt.Errorf("%w: incomplete header", ErrTruncated)
		}
		return Header{}, err
	}
	return ParseHeader(raw)
}

// ParseHeader decodes and validates a raw 112-byte blob header.
func ParseHeader(raw [HeaderSize]byte) (Header, error) {
	if string(raw[0:4]) != MagicBytes {
		return Header{}, fmt.Errorf("%w: bad magic %q", ErrInvalidHeader, string(raw[0:4]))
	}
	h := Header{
		Version:      raw[4],
		SuiteID:      raw[5],
		Flags:        raw[6],
		FrameSize:    binary.LittleEndian.Uint32(raw[8:12]),
		PlaintextLen: binary.LittleEndian.Uint64(raw[100:108]),
		KeyEpoch:     binary.LittleEndian.Uint32(raw[108:112]),
		raw:          raw,
	}
	if raw[7] != 0x00 {
		return Header{}, fmt.Errorf("%w: non-zero reserved byte 0x%02x", ErrInvalidHeader, raw[7])
	}
	copy(h.WrapNonce[:], raw[12:36])
	copy(h.WrappedDEK[:], raw[36:84])
	copy(h.NoncePrefix[:], raw[84:100])

	if err := h.validateFields(); err != nil {
		return Header{}, err
	}
	return h, nil
}

func (h Header) validateFields() error {
	if h.Version != FormatVersion {
		return fmt.Errorf("%w: unsupported version %d", ErrInvalidHeader, h.Version)
	}
	if h.SuiteID != SuiteIDV1 {
		return fmt.Errorf("%w: unsupported suite %d", ErrInvalidHeader, h.SuiteID)
	}
	if h.Flags != 0x00 {
		return fmt.Errorf("%w: 0x%02x", ErrUnsupportedFlags, h.Flags)
	}
	if h.FrameSize < MinFrameSize || h.FrameSize > MaxFrameSize {
		return fmt.Errorf("%w: frame size %d outside [%d, %d]", ErrInvalidHeader, h.FrameSize, MinFrameSize, MaxFrameSize)
	}
	if h.KeyEpoch == 0 {
		return fmt.Errorf("%w: key epoch must be >= 1", ErrInvalidHeader)
	}
	return nil
}

// Raw returns the encoded 112-byte header bytes.
func (h Header) Raw() [HeaderSize]byte {
	return h.raw
}

// encodeFrameHeader packs (plainLen, isFinal) into a uint32.
func encodeFrameHeader(plainLen uint32, isFinal bool) uint32 {
	v := plainLen & frameLengthMask
	if isFinal {
		v |= frameFinalMask
	}
	return v
}

// decodeFrameHeader unpacks (plainLen, isFinal) from a uint32.
func decodeFrameHeader(v uint32) (plainLen uint32, isFinal bool) {
	isFinal = (v & frameFinalMask) != 0
	plainLen = v & frameLengthMask
	return plainLen, isFinal
}

// buildWrapAAD binds purpose, contextID, and all immutable header bytes
// (everything except WrapNonce and WrappedDEK) so tampering fails fast during
// UnwrapDEK.
func buildWrapAAD(purpose KeyPurpose, contextID [32]byte, rawHeader [HeaderSize]byte) []byte {
	aad := make([]byte, 0, len(wrapAADDomain)+1+32+12+28)
	aad = append(aad, wrapAADDomain...)
	aad = append(aad, byte(purpose))
	aad = append(aad, contextID[:]...)
	aad = append(aad, rawHeader[0:12]...)
	aad = append(aad, rawHeader[84:112]...)
	return aad
}

// buildFrameAAD binds version, suite, purpose, contextID, frame index,
// 4-byte FrameHeader, and the complete raw 112-byte header.
func buildFrameAAD(version, suiteID uint8, purpose KeyPurpose, contextID [32]byte, frameIdx uint64, frameHdr uint32, rawHeader [HeaderSize]byte) []byte {
	aad := make([]byte, 0, 1+1+1+32+8+4+HeaderSize)
	aad = append(aad, version, suiteID, byte(purpose))
	aad = append(aad, contextID[:]...)
	var tmp8 [8]byte
	binary.LittleEndian.PutUint64(tmp8[:], frameIdx)
	aad = append(aad, tmp8[:]...)
	var tmp4 [4]byte
	binary.LittleEndian.PutUint32(tmp4[:], frameHdr)
	aad = append(aad, tmp4[:]...)
	aad = append(aad, rawHeader[:]...)
	return aad
}

func makeFrameNonce(prefix [NoncePrefixSize]byte, frameIdx uint64) [FrameNonceSize]byte {
	var nonce [FrameNonceSize]byte
	copy(nonce[0:NoncePrefixSize], prefix[:])
	binary.LittleEndian.PutUint64(nonce[NoncePrefixSize:FrameNonceSize], frameIdx)
	return nonce
}

// EncFrameStride returns the exact encrypted size of a full non-final frame:
// 4-byte FrameHeader + frameSize ciphertext + 16-byte Poly1305 tag.
func EncFrameStride(frameSize uint32) int64 {
	return int64(FrameHeaderSize) + int64(frameSize) + int64(TagSize)
}

// FrameRange describes the frame indices and inclusive HTTP byte range needed
// to read a plaintext byte range [offset, offset+length) from an encrypted blob.
type FrameRange struct {
	FirstFrame uint64
	LastFrame  uint64
	StartByte  int64 // inclusive byte offset in encrypted asset
	EndByte    int64 // inclusive byte offset in encrypted asset (server clamps at EOF)
}

// FrameRangeFor computes the encrypted byte range covering plaintext [offset, offset+length).
func FrameRangeFor(offset, length int64, frameSize uint32) (FrameRange, error) {
	if offset < 0 || length <= 0 {
		return FrameRange{}, fmt.Errorf("%w: offset=%d length=%d", ErrInvalidRange, offset, length)
	}
	if frameSize < MinFrameSize || frameSize > MaxFrameSize {
		return FrameRange{}, fmt.Errorf("%w: invalid frame size %d", ErrInvalidHeader, frameSize)
	}
	fs := int64(frameSize)
	first := uint64(offset / fs)
	last := uint64((offset + length - 1) / fs)
	stride := EncFrameStride(frameSize)
	start := int64(HeaderSize) + int64(first)*stride
	end := int64(HeaderSize) + int64(last+1)*stride - 1
	return FrameRange{
		FirstFrame: first,
		LastFrame:  last,
		StartByte:  start,
		EndByte:    end,
	}, nil
}
