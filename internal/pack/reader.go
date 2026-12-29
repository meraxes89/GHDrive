package pack

import (
	"fmt"
	"io"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/zeebo/blake3"
)

// FrameRangeForRef wraps S2's crypto.FrameRangeFor for a BlobRef and returns:
//   - fr: the encrypted byte range covering ref.Offset..ref.Offset+ref.Length-1
//   - intraFrameSkip: number of decrypted plaintext bytes to discard from the
//     start of fr.FirstFrame before reading ref.Length bytes.
//
// When fr.LastFrame > fr.FirstFrame, callers decrypt frames FirstFrame..LastFrame
// sequentially before slicing [intraFrameSkip : intraFrameSkip+ref.Length].
func FrameRangeForRef(ref BlobRef, frameSize uint32) (fr crypto.FrameRange, intraFrameSkip int64, err error) {
	if ref.Offset < 0 || ref.Length <= 0 {
		return crypto.FrameRange{}, 0, fmt.Errorf("%w: offset=%d length=%d", ErrInvalidRef, ref.Offset, ref.Length)
	}
	fr, err = crypto.FrameRangeFor(ref.Offset, ref.Length, frameSize)
	if err != nil {
		return crypto.FrameRange{}, 0, err
	}
	intraFrameSkip = ref.Offset % int64(frameSize)
	return fr, intraFrameSkip, nil
}

// CopyAndVerify streams src into dst while enforcing exact byte length and
// verifying the keyed BLAKE3-256 digest against expectedHash.
func CopyAndVerify(dst io.Writer, src io.Reader, hashKey [32]byte, expectedHash [32]byte, expectedLen int64) error {
	if expectedLen < 0 {
		return fmt.Errorf("%w: negative expected length %d", ErrInvalidSize, expectedLen)
	}
	hasher, err := blake3.NewKeyed(hashKey[:])
	if err != nil {
		return err
	}

	var written int64
	buf := make([]byte, 32*1024)
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			if written+int64(n) > expectedLen {
				return fmt.Errorf("%w: stream exceeded expected length %d", ErrInvalidSize, expectedLen)
			}
			if dst != nil {
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return werr
				}
			}
			_, _ = hasher.Write(buf[:n])
			written += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if written != expectedLen {
		return fmt.Errorf("%w: read %d bytes, expected %d", ErrInvalidSize, written, expectedLen)
	}

	var got [32]byte
	hasher.Sum(got[:0])
	if got != expectedHash {
		return ErrHashMismatch
	}
	return nil
}

// ExtractAndVerify reads ref.Length bytes from framePlaintext starting at
// intraFrameSkip, writes them to dst, and verifies keyed BLAKE3-256.
func ExtractAndVerify(dst io.Writer, framePlaintext io.Reader, intraFrameSkip int64, ref BlobRef, expectedHash [32]byte, hashKey [32]byte) error {
	if intraFrameSkip < 0 || ref.Length <= 0 {
		return fmt.Errorf("%w: skip=%d length=%d", ErrInvalidRef, intraFrameSkip, ref.Length)
	}
	if intraFrameSkip > 0 {
		skipped, err := io.CopyN(io.Discard, framePlaintext, intraFrameSkip)
		if err != nil {
			return fmt.Errorf("%w: skip %d/%d bytes: %v", ErrInvalidSize, skipped, intraFrameSkip, err)
		}
	}
	return CopyAndVerify(dst, io.LimitReader(framePlaintext, ref.Length), hashKey, expectedHash, ref.Length)
}
