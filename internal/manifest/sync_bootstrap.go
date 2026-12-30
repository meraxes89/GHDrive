package manifest

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/storage"
)

type countingReadCloser struct {
	rc         io.ReadCloser
	bytesRead  int64
	lastEmitAt time.Time
	onTick     func(n int64)
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.rc.Read(p)
	if n > 0 {
		c.bytesRead += int64(n)
		if c.onTick != nil {
			now := time.Now()
			if err == io.EOF || now.Sub(c.lastEmitAt) >= 100*time.Millisecond {
				c.lastEmitAt = now
				c.onTick(c.bytesRead)
			}
		}
	}
	return n, err
}

func (c *countingReadCloser) Close() error { return c.rc.Close() }

// snapshotBootstrapper downloads and merges non-dominated remote snapshots.
type snapshotBootstrapper struct {
	store   storage.BlobStore
	keyring *crypto.Keyring
	idx     *Index
}

func (b snapshotBootstrapper) bootstrap(ctx context.Context, vols []storage.VolumeInfo, opts SyncOptions) (int, error) {
	if len(vols) == 0 {
		return 0, nil
	}

	type snapAsset struct {
		volTag string
		asset  storage.AssetInfo
	}
	var snapAssets []snapAsset
	var totalBytes int64
	for _, v := range vols {
		assets, err := b.store.List(ctx, v.Tag)
		if err != nil {
			return 0, err
		}
		for _, a := range assets {
			if _, _, _, ok := ParseSnapAssetName(a.Name); !ok {
				continue
			}
			snapAssets = append(snapAssets, snapAsset{volTag: v.Tag, asset: a})
			if a.Size > 0 {
				totalBytes += a.Size
			}
		}
	}
	if len(snapAssets) == 0 {
		return 0, nil
	}

	var all []SnapshotMeta
	rawByName := make(map[string][]byte, len(snapAssets))
	var doneBytes int64
	for i, sa := range snapAssets {
		rc, _, err := b.store.Get(ctx, sa.volTag, sa.asset.Name)
		if err != nil {
			return 0, err
		}
		crc := &countingReadCloser{
			rc: rc,
			onTick: func(n int64) {
				opts.emit(SyncProgress{
					Phase:      SyncPhaseBootstrap,
					Done:       i,
					Total:      len(snapAssets),
					BytesDone:  doneBytes + n,
					BytesTotal: totalBytes,
					Message:    fmt.Sprintf("downloading snapshot %s", sa.asset.Name),
				})
			},
		}
		enc, err := io.ReadAll(crc)
		_ = crc.Close()
		if err != nil {
			return 0, err
		}
		doneBytes += int64(len(enc))
		plain, err := DecryptMetaBlob(b.keyring, "meta", sa.asset.Name, enc, MaxSnapPlainBytes)
		if err != nil {
			return 0, err
		}
		hdr, err := ReadSnapshotHeader(plain)
		if err != nil {
			return 0, err
		}
		all = append(all, SnapshotMeta{ReleaseTag: sa.volTag, AssetName: sa.asset.Name, Header: hdr})
		rawByName[sa.asset.Name] = plain
		opts.emit(SyncProgress{
			Phase:      SyncPhaseBootstrap,
			Done:       i + 1,
			Total:      len(snapAssets),
			BytesDone:  doneBytes,
			BytesTotal: totalBytes,
			Message:    fmt.Sprintf("loaded snapshot %s", sa.asset.Name),
		})
	}

	selected := SelectNonDominatedSnapshots(all)
	merged := 0
	for _, sm := range selected {
		if _, err := b.idx.ApplySnapshotStream(rawByName[sm.AssetName]); err != nil {
			return merged, err
		}
		merged++
	}
	return merged, nil
}
