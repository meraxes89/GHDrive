package engine

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/volume"
	"github.com/zeebo/blake3"
)

// StreamFile streams the decrypted plaintext of logicalPath directly to w,
// verifying per-frame Poly1305 before writing and full-file keyed BLAKE3 at EOF.
func (e *Engine) StreamFile(ctx context.Context, logicalPath string, w io.Writer) (int64, error) {
	lp := normalizeRemotePrefix(logicalPath)
	if err := manifest.ValidateLogicalPath(lp); err != nil {
		return 0, err
	}
	entry, ok, err := e.deps.Manifest.Index.Entries().Get(lp)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, os.ErrNotExist
	}
	if entry.Kind != manifest.KindFile {
		return 0, fmt.Errorf("%w: %s", ErrNotAFile, lp)
	}
	if entry.Size == 0 || len(entry.Refs) == 0 {
		return 0, nil
	}

	ek, err := e.deps.Keyring.Current()
	if err != nil {
		return 0, err
	}
	hasher, err := blake3.NewKeyed(ek.HashKey[:])
	if err != nil {
		return 0, err
	}
	mw := io.MultiWriter(w, hasher)

	var total int64
	for _, ref := range entry.Refs {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		replicas, _, rerr := selectReplicas(e.deps.Manifest.Index, ref.BlobID)
		if rerr != nil {
			return total, rerr
		}
		assetName := volume.FormatDataAssetName(ref.BlobID)

		var refErr error
		for _, rep := range replicas {
			rc, _, gerr := e.deps.Store.Get(ctx, rep.ReleaseTag, assetName)
			if gerr != nil {
				refErr = gerr
				continue
			}
			dr, derr := crypto.NewDecryptReader(rc, e.deps.Keyring, crypto.PurposeData, ref.BlobID)
			if derr != nil {
				_ = rc.Close()
				refErr = fmt.Errorf("%w: %v", ErrCorruptData, derr)
				continue
			}
			if ref.Offset > 0 {
				if _, err := io.CopyN(io.Discard, dr, ref.Offset); err != nil {
					_ = dr.Close()
					_ = rc.Close()
					refErr = fmt.Errorf("%w: %v", ErrCorruptData, err)
					continue
				}
			}
			n, cerr := io.CopyN(mw, dr, ref.Length)
			_ = dr.Close()
			_ = rc.Close()
			if cerr != nil {
				refErr = fmt.Errorf("%w: %v", ErrCorruptData, cerr)
				continue
			}
			total += n
			refErr = nil
			break
		}
		if refErr != nil {
			return total, refErr
		}
	}

	var got [32]byte
	hasher.Sum(got[:0])
	if got != entry.ContentHash {
		return total, fmt.Errorf("%w: content hash mismatch for %s", ErrCorruptData, lp)
	}
	_ = pack.ChunkAlgoFixed64MPack
	return total, nil
}
