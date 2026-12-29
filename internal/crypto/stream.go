package crypto

import (
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"golang.org/x/crypto/chacha20poly1305"
)

// EncryptOptions configures streaming blob encryption.
type EncryptOptions struct {
	Purpose      KeyPurpose
	ContextID    [32]byte
	FrameSize    uint32 // 0 defaults to DefaultFrameSize (4 MiB)
	PlaintextLen uint64 // 0 defaults to UnknownPlaintextLen unless KnowEmpty is true
	KnowEmpty    bool   // set true when encrypting a known 0-byte blob
}

// EncryptWriter streams plaintext into GHDrive v1 framed ciphertext using
// constant RAM and pooled 4 MiB buffers.
type EncryptWriter struct {
	dst       io.Writer
	hdr       Header
	aead      cipher.AEAD
	dek       [DEKSize]byte
	purpose   KeyPurpose
	contextID [32]byte

	frameIdx uint64
	plainBuf *frameBuf
	encBuf   *frameBuf
	closed   bool
}

// NewEncryptWriter initializes the blob header, writes it to dst, and prepares
// the streaming AEAD frame writer.
func NewEncryptWriter(dst io.Writer, kr *Keyring, opts EncryptOptions) (*EncryptWriter, error) {
	if dst == nil {
		return nil, errors.New("nil destination writer")
	}
	if kr == nil {
		return nil, fmt.Errorf("%w: nil keyring", ErrInvalidKey)
	}
	ek, err := kr.Current()
	if err != nil {
		return nil, err
	}
	wrapKey, err := ek.wrapKeyFor(opts.Purpose)
	if err != nil {
		return nil, err
	}

	frameSize := opts.FrameSize
	if frameSize == 0 {
		frameSize = DefaultFrameSize
	}
	ptLen := opts.PlaintextLen
	if ptLen == 0 && !opts.KnowEmpty {
		ptLen = UnknownPlaintextLen
	}

	dek, err := generateDEK()
	if err != nil {
		return nil, err
	}
	prefix, err := generateNoncePrefix()
	if err != nil {
		clear(dek[:])
		return nil, err
	}

	hdr := Header{
		Version:      FormatVersion,
		SuiteID:      SuiteIDV1,
		Flags:        0x00,
		FrameSize:    frameSize,
		NoncePrefix:  prefix,
		PlaintextLen: ptLen,
		KeyEpoch:     ek.Epoch,
	}
	raw, err := hdr.Encode()
	if err != nil {
		clear(dek[:])
		return nil, err
	}

	wrapNonce, wrappedDEK, err := wrapDEK(wrapKey, dek, opts.Purpose, opts.ContextID, raw)
	if err != nil {
		clear(dek[:])
		return nil, err
	}
	hdr.WrapNonce = wrapNonce
	hdr.WrappedDEK = wrappedDEK
	raw, err = hdr.Encode()
	if err != nil {
		clear(dek[:])
		return nil, err
	}

	aead, err := chacha20poly1305.NewX(dek[:])
	if err != nil {
		clear(dek[:])
		return nil, fmt.Errorf("%w: init frame aead: %v", ErrInvalidKey, err)
	}

	if _, err := dst.Write(raw[:]); err != nil {
		clear(dek[:])
		return nil, err
	}

	return &EncryptWriter{
		dst:       dst,
		hdr:       hdr,
		aead:      aead,
		dek:       dek,
		purpose:   opts.Purpose,
		contextID: opts.ContextID,
		plainBuf:  getPlainBuf(int(frameSize)),
		encBuf:    getEncBuf(FrameHeaderSize + int(frameSize) + TagSize),
	}, nil
}

// Header returns the encoded blob header written to dst.
func (w *EncryptWriter) Header() Header {
	return w.hdr
}

// Write buffers plaintext and flushes full non-final frames only when
// subsequent bytes arrive, ensuring exact FrameSize multiples emit a single
// final full frame without an empty trailing frame.
func (w *EncryptWriter) Write(p []byte) (int, error) {
	if w.closed {
		return 0, errors.New("write on closed EncryptWriter")
	}
	written := 0
	fs := int(w.hdr.FrameSize)

	for len(p) > 0 {
		// If buffer is already full and more bytes are arriving, flush as non-final.
		if len(w.plainBuf.b) == fs {
			if err := w.flushFrame(false); err != nil {
				return written, err
			}
		}
		space := fs - len(w.plainBuf.b)
		if space > len(p) {
			space = len(p)
		}
		w.plainBuf.b = append(w.plainBuf.b, p[:space]...)
		p = p[space:]
		written += space
	}
	return written, nil
}

// Close flushes the final authenticated frame (even if 0 bytes), zeroes key
// material, and returns pooled buffers.
func (w *EncryptWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	defer func() {
		clear(w.dek[:])
		putPlainBuf(w.plainBuf)
		putEncBuf(w.encBuf)
		w.plainBuf = nil
		w.encBuf = nil
	}()
	return w.flushFrame(true)
}

func (w *EncryptWriter) flushFrame(isFinal bool) error {
	plain := w.plainBuf.b
	frameHdr := encodeFrameHeader(uint32(len(plain)), isFinal)
	nonce := makeFrameNonce(w.hdr.NoncePrefix, w.frameIdx)
	aad := buildFrameAAD(w.hdr.Version, w.hdr.SuiteID, w.purpose, w.contextID, w.frameIdx, frameHdr, w.hdr.raw)

	out := w.encBuf.b[:FrameHeaderSize]
	binary.LittleEndian.PutUint32(out[0:FrameHeaderSize], frameHdr)
	out = w.aead.Seal(out, nonce[:], plain, aad)
	w.encBuf.b = out

	if _, err := w.dst.Write(out); err != nil {
		return err
	}
	w.frameIdx++
	clear(plain)
	w.plainBuf.b = w.plainBuf.b[:0]
	return nil
}

// DecryptReader streams verified plaintext from a GHDrive v1 encrypted blob.
// No unauthenticated byte is ever copied into caller buffers.
type DecryptReader struct {
	src       io.Reader
	hdr       Header
	aead      cipher.AEAD
	dek       [DEKSize]byte
	purpose   KeyPurpose
	contextID [32]byte

	frameIdx   uint64
	totalPlain uint64
	sawFinal   bool
	closed     bool

	plainBuf *frameBuf
	plainOff int
	encBuf   *frameBuf
}

// NewDecryptReader reads and validates the 112-byte header and immediately
// unwraps the DEK (authenticating KeyEpoch, Purpose, ContextID, and immutable
// header fields before reading frame 0).
func NewDecryptReader(src io.Reader, kr *Keyring, purpose KeyPurpose, contextID [32]byte) (*DecryptReader, error) {
	if src == nil {
		return nil, errors.New("nil source reader")
	}
	if kr == nil {
		return nil, fmt.Errorf("%w: nil keyring", ErrInvalidKey)
	}
	hdr, err := DecodeHeader(src)
	if err != nil {
		return nil, err
	}
	ek, err := kr.Epoch(hdr.KeyEpoch)
	if err != nil {
		return nil, err
	}
	wrapKey, err := ek.wrapKeyFor(purpose)
	if err != nil {
		return nil, err
	}
	dek, err := unwrapDEK(wrapKey, hdr, purpose, contextID)
	if err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.NewX(dek[:])
	if err != nil {
		clear(dek[:])
		return nil, fmt.Errorf("%w: init frame aead: %v", ErrInvalidKey, err)
	}
	return &DecryptReader{
		src:       src,
		hdr:       hdr,
		aead:      aead,
		dek:       dek,
		purpose:   purpose,
		contextID: contextID,
		plainBuf:  getPlainBuf(int(hdr.FrameSize)),
		encBuf:    getEncBuf(FrameHeaderSize + int(hdr.FrameSize) + TagSize),
	}, nil
}

// Header returns the decoded blob header.
func (r *DecryptReader) Header() Header {
	return r.hdr
}

// Read returns verified plaintext bytes. Each frame is fully authenticated
// before any byte is copied to p.
func (r *DecryptReader) Read(p []byte) (int, error) {
	if r.closed {
		return 0, io.EOF
	}
	for r.plainOff >= len(r.plainBuf.b) {
		if r.sawFinal {
			return 0, io.EOF
		}
		if err := r.readNextFrame(); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.plainBuf.b[r.plainOff:])
	r.plainOff += n
	return n, nil
}

// Close zeroes key material and returns pooled buffers.
func (r *DecryptReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	clear(r.dek[:])
	putPlainBuf(r.plainBuf)
	putEncBuf(r.encBuf)
	r.plainBuf = nil
	r.encBuf = nil
	return nil
}

func (r *DecryptReader) readNextFrame() error {
	var hdrBytes [FrameHeaderSize]byte
	if _, err := io.ReadFull(r.src, hdrBytes[:]); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return fmt.Errorf("%w: EOF before final frame (frame %d)", ErrTruncated, r.frameIdx)
		}
		return err
	}
	frameHdr := binary.LittleEndian.Uint32(hdrBytes[:])
	plainLen, isFinal := decodeFrameHeader(frameHdr)

	if plainLen > r.hdr.FrameSize {
		return fmt.Errorf("%w: frame %d plainLen %d exceeds FrameSize %d", ErrAuthFailed, r.frameIdx, plainLen, r.hdr.FrameSize)
	}
	if !isFinal && plainLen != r.hdr.FrameSize {
		return fmt.Errorf("%w: non-final frame %d plainLen %d != FrameSize %d", ErrAuthFailed, r.frameIdx, plainLen, r.hdr.FrameSize)
	}

	ctLen := int(plainLen) + TagSize
	enc := r.encBuf.b[:ctLen]
	if _, err := io.ReadFull(r.src, enc); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return fmt.Errorf("%w: incomplete frame %d", ErrTruncated, r.frameIdx)
		}
		return err
	}

	nonce := makeFrameNonce(r.hdr.NoncePrefix, r.frameIdx)
	aad := buildFrameAAD(r.hdr.Version, r.hdr.SuiteID, r.purpose, r.contextID, r.frameIdx, frameHdr, r.hdr.raw)

	clear(r.plainBuf.b[:cap(r.plainBuf.b)])
	plain, err := r.aead.Open(r.plainBuf.b[:0], nonce[:], enc, aad)
	if err != nil {
		clear(r.plainBuf.b[:cap(r.plainBuf.b)])
		return fmt.Errorf("%w: frame %d", ErrAuthFailed, r.frameIdx)
	}

	r.plainBuf.b = plain
	r.plainOff = 0
	r.totalPlain += uint64(len(plain))
	r.frameIdx++

	if isFinal {
		r.sawFinal = true
		if r.hdr.PlaintextLen != UnknownPlaintextLen && r.totalPlain != r.hdr.PlaintextLen {
			clear(r.plainBuf.b[:cap(r.plainBuf.b)])
			r.plainBuf.b = r.plainBuf.b[:0]
			return fmt.Errorf("%w: plaintext length mismatch (got %d, header %d)", ErrTruncated, r.totalPlain, r.hdr.PlaintextLen)
		}
		// Ensure no unauthenticated trailing bytes follow the final frame.
		var extra [1]byte
		n, err := r.src.Read(extra[:])
		if n > 0 {
			clear(r.plainBuf.b[:cap(r.plainBuf.b)])
			r.plainBuf.b = r.plainBuf.b[:0]
			return fmt.Errorf("%w: found bytes after final frame", ErrTrailingData)
		}
		if err != nil && err != io.EOF {
			return err
		}
	}
	return nil
}

// DecryptFrameAt authenticates and decrypts a single frame fetched via HTTP
// Range (without reading earlier frames). Returns (plaintext, isFinal, err).
func DecryptFrameAt(
	hdr Header,
	kr *Keyring,
	purpose KeyPurpose,
	contextID [32]byte,
	frameIdx uint64,
	encFrame []byte,
	dst []byte,
) ([]byte, bool, error) {
	if kr == nil {
		return nil, false, fmt.Errorf("%w: nil keyring", ErrInvalidKey)
	}
	if len(encFrame) < FrameHeaderSize+TagSize {
		return nil, false, fmt.Errorf("%w: frame buffer too short (%d bytes)", ErrTruncated, len(encFrame))
	}
	ek, err := kr.Epoch(hdr.KeyEpoch)
	if err != nil {
		return nil, false, err
	}
	wrapKey, err := ek.wrapKeyFor(purpose)
	if err != nil {
		return nil, false, err
	}
	dek, err := unwrapDEK(wrapKey, hdr, purpose, contextID)
	if err != nil {
		return nil, false, err
	}
	defer clear(dek[:])

	frameHdr := binary.LittleEndian.Uint32(encFrame[0:FrameHeaderSize])
	plainLen, isFinal := decodeFrameHeader(frameHdr)
	if plainLen > hdr.FrameSize {
		return nil, false, fmt.Errorf("%w: frame %d plainLen %d exceeds FrameSize %d", ErrAuthFailed, frameIdx, plainLen, hdr.FrameSize)
	}
	if !isFinal && plainLen != hdr.FrameSize {
		return nil, false, fmt.Errorf("%w: non-final frame %d plainLen %d != FrameSize %d", ErrAuthFailed, frameIdx, plainLen, hdr.FrameSize)
	}

	wantLen := FrameHeaderSize + int(plainLen) + TagSize
	if len(encFrame) != wantLen {
		return nil, false, fmt.Errorf("%w: frame %d length %d != expected %d", ErrTruncated, frameIdx, len(encFrame), wantLen)
	}

	aead, err := chacha20poly1305.NewX(dek[:])
	if err != nil {
		return nil, false, fmt.Errorf("%w: init frame aead: %v", ErrInvalidKey, err)
	}
	nonce := makeFrameNonce(hdr.NoncePrefix, frameIdx)
	aad := buildFrameAAD(hdr.Version, hdr.SuiteID, purpose, contextID, frameIdx, frameHdr, hdr.raw)
	plain, err := aead.Open(dst[:0], nonce[:], encFrame[FrameHeaderSize:], aad)
	if err != nil {
		return nil, false, fmt.Errorf("%w: frame %d", ErrAuthFailed, frameIdx)
	}
	return plain, isFinal, nil
}
