package manifest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/storage"
)

// CommitBatch validates ops, persists an immutable encrypted GHM1 event in the
// durable outbox (before uploading!), uploads it to meta-<devID>-NNNNN, and
// applies it locally on success.
func (m *Manager) CommitBatch(ctx context.Context, ops []EventOp) (*Event, string, error) {
	if len(ops) == 0 {
		return nil, "", nil
	}
	lk, err := AcquireLock(m.StateDir)
	if err != nil {
		return nil, "", err
	}
	defer lk.Release()
	return m.CommitBatchWithLockHeld(ctx, ops)
}

// CommitBatchWithLockHeld commits ops assuming the caller already holds manifest.lock.
func (m *Manager) CommitBatchWithLockHeld(ctx context.Context, ops []EventOp) (*Event, string, error) {
	if len(ops) == 0 {
		return nil, "", nil
	}

	nowMS := m.now().UnixMilli()
	curHLC, err := m.Index.GetLocalHLC()
	if err != nil {
		return nil, "", err
	}
	if !curHLC.IsZero() && nowMS-curHLC.WallMS > m.maxDrift().Milliseconds() {
		return nil, "", fmt.Errorf("%w: local clock %d is > %s ahead of vault HLC %d", ErrClockSkew, nowMS, m.maxDrift(), curHLC.WallMS)
	}
	nextHLC, err := Tick(curHLC, nowMS)
	if err != nil {
		return nil, "", err
	}
	lastSeq, err := m.Index.GetLastSeq()
	if err != nil {
		return nil, "", err
	}
	nextSeq := lastSeq + 1

	ev := &Event{
		DeviceID: m.DeviceID,
		Seq:      nextSeq,
		HLC:      nextHLC,
		Ops:      ops,
	}
	if err := ValidateEvent(ev); err != nil {
		return nil, "", err
	}

	plain, err := EncodeEvent(ev)
	if err != nil {
		return nil, "", err
	}
	assetName, err := EventAssetName(nextHLC, m.DeviceID, nextSeq)
	if err != nil {
		return nil, "", err
	}
	enc, err := EncryptMetaBlob(m.Keyring, "meta", assetName, plain)
	if err != nil {
		return nil, "", err
	}

	volTag, err := pickActiveMetaVolume(ctx, m.Store, MetaVolumeTagPrefix(m.DeviceID), m.maxAssets())
	if err != nil {
		return nil, "", err
	}

	outboxDir := filepath.Join(m.StateDir, "outbox")
	if err := os.MkdirAll(outboxDir, 0700); err != nil {
		return nil, "", err
	}
	encPath := filepath.Join(outboxDir, assetName)
	if err := writeFileAtomic(encPath, enc); err != nil {
		return nil, "", err
	}

	rec := OutboxRecord{
		Seq:        nextSeq,
		AssetName:  assetName,
		ReleaseTag: volTag,
		HLC:        nextHLC,
		EncPath:    encPath,
		EncSize:    int64(len(enc)),
		State:      "pending",
		CreatedAt:  m.now().Unix(),
	}
	if err := m.Index.Outbox().Record(rec); err != nil {
		return nil, "", err
	}

	fl := outboxFlusher{store: m.Store, keyring: m.Keyring, idx: m.Index, deviceID: m.DeviceID}
	if _, err := fl.upload(ctx, rec); err != nil {
		return ev, assetName, err
	}
	return ev, assetName, nil
}

// compactor builds and uploads an immutable manifest snapshot.
type compactor struct {
	store     storage.BlobStore
	keyring   *crypto.Keyring
	idx       *Index
	deviceID  string
	maxAssets int
	now       func() time.Time
}

func (c compactor) compact(ctx context.Context, purgeFloor HLC) (string, SnapHeader, error) {
	pending, err := c.idx.Outbox().HasPending()
	if err != nil {
		return "", SnapHeader{}, err
	}
	if pending {
		return "", SnapHeader{}, ErrOutboxNotEmpty
	}

	entryRepo := c.idx.Entries()
	entries, err := entryRepo.ListAll(true)
	if err != nil {
		return "", SnapHeader{}, err
	}
	if !purgeFloor.IsZero() {
		kept := make([]FileEntry, 0, len(entries))
		for _, e := range entries {
			if e.Kind == KindTombstone && CompareHLC(e.HLC, purgeFloor) < 0 {
				continue
			}
			kept = append(kept, e)
		}
		entries = kept
	}
	blobs, err := entryRepo.ListAllBlobs()
	if err != nil {
		return "", SnapHeader{}, err
	}
	seqSet, err := c.idx.BuildSeqSet()
	if err != nil {
		return "", SnapHeader{}, err
	}

	curHLC, err := c.idx.GetLocalHLC()
	if err != nil {
		return "", SnapHeader{}, err
	}
	snapHLC, err := Tick(curHLC, c.now().UnixMilli())
	if err != nil {
		return "", SnapHeader{}, err
	}
	lastSeq, err := c.idx.GetLastSeq()
	if err != nil {
		return "", SnapHeader{}, err
	}
	snapSeq := lastSeq + 1

	hdr := SnapHeader{
		DeviceID:      c.deviceID,
		SnapSeq:       snapSeq,
		CreatedHLC:    snapHLC,
		PurgeFloorHLC: purgeFloor,
		IncludedSeq:   seqSet,
		EntryCount:    uint64(len(entries)),
		BlobCount:     uint64(len(blobs)),
	}

	var plainBuf bytes.Buffer
	if err := WriteSnapshot(
		&plainBuf,
		hdr,
		func(fn func(FileEntry) error) error {
			for _, e := range entries {
				if err := fn(e); err != nil {
					return err
				}
			}
			return nil
		},
		func(fn func(BlobRecord) error) error {
			for _, b := range blobs {
				if err := fn(b); err != nil {
					return err
				}
			}
			return nil
		},
	); err != nil {
		return "", SnapHeader{}, err
	}

	assetName, err := SnapAssetName(snapHLC, c.deviceID, snapSeq)
	if err != nil {
		return "", SnapHeader{}, err
	}
	enc, err := EncryptMetaBlob(c.keyring, "meta", assetName, plainBuf.Bytes())
	if err != nil {
		return "", SnapHeader{}, err
	}
	volTag, err := pickActiveMetaVolume(ctx, c.store, SnapTagPrefix, c.maxAssets)
	if err != nil {
		return "", SnapHeader{}, err
	}
	if _, err := c.store.Put(ctx, volTag, assetName, bytes.NewReader(enc), storage.PutOptions{
		Size:        int64(len(enc)),
		ContentType: "application/octet-stream",
	}); err != nil {
		var exists *storage.AlreadyExistsError
		if !errors.As(err, &exists) || exists.Existing.Size != int64(len(enc)) {
			return "", SnapHeader{}, err
		}
	}
	return assetName, hdr, nil
}

// Compact writes a new immutable snapshot containing all local entries (keeping
// tombstones indefinitely unless purgeFloor is explicitly non-zero) and uploads
// it to meta-snap-NNNNN. Requires an empty outbox.
func (m *Manager) Compact(ctx context.Context, purgeFloor HLC) (string, SnapHeader, error) {
	lk, err := AcquireLock(m.StateDir)
	if err != nil {
		return "", SnapHeader{}, err
	}
	defer lk.Release()

	c := compactor{
		store:     m.Store,
		keyring:   m.Keyring,
		idx:       m.Index,
		deviceID:  m.DeviceID,
		maxAssets: m.maxAssets(),
		now:       m.now,
	}
	return c.compact(ctx, purgeFloor)
}
