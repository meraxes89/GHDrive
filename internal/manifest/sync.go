package manifest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/storage"
)

// Manager orchestrates lock-serialized Sync, CommitBatch, and Compact across
// S3 BlobStore, S2 Keyring, and the local SQLite Index.
type Manager struct {
	Store          storage.BlobStore
	Keyring        *crypto.Keyring
	Index          *Index
	StateDir       string
	DeviceID       string
	VolumeMaxAsset int // Soft cap per meta-* release (defaults to 950)
	MaxClockDrift  time.Duration
	Now            func() time.Time
	Logger         *slog.Logger
}

func (m *Manager) log() *slog.Logger {
	if m.Logger != nil {
		return m.Logger
	}
	return slog.New(slog.DiscardHandler)
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) maxAssets() int {
	if m.VolumeMaxAsset > 0 {
		return m.VolumeMaxAsset
	}
	return 950
}

func (m *Manager) maxDrift() time.Duration {
	if m.MaxClockDrift > 0 {
		return m.MaxClockDrift
	}
	return DefaultMaxDrift
}

// SyncResult summarizes one Pull -> Merge -> Outbox Push sync pass.
type SyncResult struct {
	SnapshotsMerged int
	EventsApplied   int
	EventsPushed    int
	Quarantined     int
	Conflicts       []TreeConflict
	Warnings        []string
}

// SyncPull bootstraps/merges non-dominated snapshots and replays all un-applied
// remote events (including OpBlobState) WITHOUT flushing local outbox_events.
func (m *Manager) SyncPull(ctx context.Context) (SyncResult, error) {
	lk, err := AcquireLock(m.StateDir)
	if err != nil {
		return SyncResult{}, err
	}
	defer lk.Release()
	return m.SyncPullWithLockHeld(ctx)
}

// SyncPullWithLockHeld runs SyncPull assuming the caller already holds manifest.lock.
func (m *Manager) SyncPullWithLockHeld(ctx context.Context) (SyncResult, error) {
	var res SyncResult

	snapsMerged, err := m.bootstrapSnapshotsLocked(ctx)
	if err != nil {
		return res, err
	}
	res.SnapshotsMerged = snapsMerged

	applied, quarantined, warnings, err := m.replayEventsLocked(ctx)
	if err != nil {
		return res, err
	}
	res.EventsApplied = applied
	res.Quarantined = quarantined
	res.Warnings = warnings

	conflicts, err := m.Index.ValidateTreeConflicts()
	if err != nil {
		return res, err
	}
	res.Conflicts = conflicts
	return res, nil
}

// FlushOutbox uploads all pending durable local outbox events in seq order.
func (m *Manager) FlushOutbox(ctx context.Context) (int, error) {
	lk, err := AcquireLock(m.StateDir)
	if err != nil {
		return 0, err
	}
	defer lk.Release()
	return m.flushOutboxLocked(ctx)
}

// Sync runs SyncPull followed by FlushOutbox so remote OpBlobState updates are
// always observed before any queued offline outbox event is published.
func (m *Manager) Sync(ctx context.Context) (SyncResult, error) {
	lk, err := AcquireLock(m.StateDir)
	if err != nil {
		return SyncResult{}, err
	}
	defer lk.Release()
	return m.SyncWithLockHeld(ctx)
}

// SyncWithLockHeld runs SyncPull then FlushOutbox assuming manifest.lock is held.
func (m *Manager) SyncWithLockHeld(ctx context.Context) (SyncResult, error) {
	res, err := m.SyncPullWithLockHeld(ctx)
	if err != nil {
		return res, err
	}
	pushed, err := m.flushOutboxLocked(ctx)
	if err != nil {
		return res, err
	}
	res.EventsPushed = pushed
	return res, nil
}

// ReplaceOutboxWithNoop replaces an un-uploaded outbox event seq with an empty
// GHM1 event (OpCount == 0) so SeqSet remains contiguous after discarding a
// retired-blob outbox event.
func (m *Manager) ReplaceOutboxWithNoop(ctx context.Context, seq uint64) error {
	lk, err := AcquireLock(m.StateDir)
	if err != nil {
		return err
	}
	defer lk.Release()

	list, err := m.Index.ListOutbox()
	if err != nil {
		return err
	}
	var target *OutboxRecord
	for i := range list {
		if list[i].Seq == seq {
			target = &list[i]
			break
		}
	}
	if target == nil {
		return nil
	}

	ev := &Event{
		DeviceID: m.DeviceID,
		Seq:      target.Seq,
		HLC:      target.HLC,
		Ops:      nil,
	}
	plain, err := EncodeEvent(ev)
	if err != nil {
		return err
	}
	enc, err := EncryptMetaBlob(m.Keyring, "meta", target.AssetName, plain)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(target.EncPath, enc); err != nil {
		return err
	}
	target.EncSize = int64(len(enc))
	target.LastError = ""
	if err := m.Index.DeleteOutbox(target.Seq); err != nil {
		return err
	}
	if err := m.Index.RecordOutboxEvent(*target); err != nil {
		return err
	}
	_, err = m.uploadOutboxRecord(ctx, *target)
	return err
}

// MarkOutboxUploadedRemote marks a pending outbox row as applied locally when
// store.Head confirms it was already uploaded remotely.
func (m *Manager) MarkOutboxUploadedRemote(rec OutboxRecord) error {
	data, err := os.ReadFile(rec.EncPath)
	if err != nil {
		return err
	}
	plain, err := DecryptMetaBlob(m.Keyring, "meta", rec.AssetName, data, MaxEventPlainBytes)
	if err != nil {
		return err
	}
	ev, err := DecodeEvent(plain)
	if err != nil {
		return err
	}
	if err := m.Index.ApplyEvent(rec.AssetName, rec.ReleaseTag, ev, ev.HLC); err != nil {
		return err
	}
	_ = os.Remove(rec.EncPath)
	return m.Index.DeleteOutbox(rec.Seq)
}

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
		// Jump forward is only blocked if local clock is wildly ahead of remote
		// vault state; check against nowMS > curHLC + maxDrift when curHLC was synced.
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

	volTag, err := m.pickActiveMetaVolume(ctx, MetaVolumeTagPrefix(m.DeviceID))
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
	if err := m.Index.RecordOutboxEvent(rec); err != nil {
		return nil, "", err
	}

	if _, err := m.uploadOutboxRecord(ctx, rec); err != nil {
		return ev, assetName, err
	}
	return ev, assetName, nil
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

	pending, err := m.Index.HasPendingOutbox()
	if err != nil {
		return "", SnapHeader{}, err
	}
	if pending {
		return "", SnapHeader{}, ErrOutboxNotEmpty
	}

	entries, err := m.Index.ListAllEntries(true)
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
	blobs, err := m.Index.ListAllBlobs()
	if err != nil {
		return "", SnapHeader{}, err
	}
	seqSet, err := m.Index.BuildSeqSet()
	if err != nil {
		return "", SnapHeader{}, err
	}

	curHLC, err := m.Index.GetLocalHLC()
	if err != nil {
		return "", SnapHeader{}, err
	}
	snapHLC, err := Tick(curHLC, m.now().UnixMilli())
	if err != nil {
		return "", SnapHeader{}, err
	}
	lastSeq, err := m.Index.GetLastSeq()
	if err != nil {
		return "", SnapHeader{}, err
	}
	snapSeq := lastSeq + 1

	hdr := SnapHeader{
		DeviceID:      m.DeviceID,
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

	assetName, err := SnapAssetName(snapHLC, m.DeviceID, snapSeq)
	if err != nil {
		return "", SnapHeader{}, err
	}
	enc, err := EncryptMetaBlob(m.Keyring, "meta", assetName, plainBuf.Bytes())
	if err != nil {
		return "", SnapHeader{}, err
	}
	volTag, err := m.pickActiveMetaVolume(ctx, SnapTagPrefix)
	if err != nil {
		return "", SnapHeader{}, err
	}
	if _, err := m.Store.Put(ctx, volTag, assetName, bytes.NewReader(enc), storage.PutOptions{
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

// --- Internal helpers ---

func (m *Manager) flushOutboxLocked(ctx context.Context) (int, error) {
	records, err := m.Index.ListOutbox()
	if err != nil {
		return 0, err
	}
	pushed := 0
	for _, rec := range records {
		if _, err := m.uploadOutboxRecord(ctx, rec); err != nil {
			return pushed, err
		}
		pushed++
	}
	return pushed, nil
}

func (m *Manager) uploadOutboxRecord(ctx context.Context, rec OutboxRecord) (*Event, error) {
	data, err := os.ReadFile(rec.EncPath)
	if err != nil {
		_ = m.Index.UpdateOutboxError(rec.Seq, err.Error())
		return nil, err
	}
	if _, err := m.Store.EnsureVolume(ctx, rec.ReleaseTag); err != nil {
		_ = m.Index.UpdateOutboxError(rec.Seq, err.Error())
		return nil, err
	}
	if _, err := m.Store.Put(ctx, rec.ReleaseTag, rec.AssetName, bytes.NewReader(data), storage.PutOptions{
		Size:        int64(len(data)),
		ContentType: "application/octet-stream",
	}); err != nil {
		var exists *storage.AlreadyExistsError
		if !errors.As(err, &exists) || exists.Existing.Size != int64(len(data)) {
			_ = m.Index.UpdateOutboxError(rec.Seq, err.Error())
			return nil, err
		}
	}

	plain, err := DecryptMetaBlob(m.Keyring, "meta", rec.AssetName, data, MaxEventPlainBytes)
	if err != nil {
		return nil, err
	}
	ev, err := DecodeEvent(plain)
	if err != nil {
		return nil, err
	}
	if err := m.Index.ApplyEvent(rec.AssetName, rec.ReleaseTag, ev, ev.HLC); err != nil {
		return nil, err
	}
	if err := m.Index.DeleteOutbox(rec.Seq); err != nil {
		return nil, err
	}
	_ = os.Remove(rec.EncPath)
	return ev, nil
}

func (m *Manager) bootstrapSnapshotsLocked(ctx context.Context) (int, error) {
	vols, err := m.Store.ListVolumes(ctx, SnapTagPrefix)
	if err != nil {
		return 0, err
	}
	if len(vols) == 0 {
		return 0, nil
	}

	type rawSnap struct {
		meta  SnapshotMeta
		plain []byte
	}
	var all []SnapshotMeta
	rawByName := make(map[string][]byte)

	for _, v := range vols {
		assets, err := m.Store.List(ctx, v.Tag)
		if err != nil {
			return 0, err
		}
		for _, a := range assets {
			if _, _, _, ok := ParseSnapAssetName(a.Name); !ok {
				continue
			}
			rc, _, err := m.Store.Get(ctx, v.Tag, a.Name)
			if err != nil {
				return 0, err
			}
			enc, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				return 0, err
			}
			plain, err := DecryptMetaBlob(m.Keyring, "meta", a.Name, enc, MaxSnapPlainBytes)
			if err != nil {
				return 0, err
			}
			hdr, err := ReadSnapshotHeader(plain)
			if err != nil {
				return 0, err
			}
			all = append(all, SnapshotMeta{ReleaseTag: v.Tag, AssetName: a.Name, Header: hdr})
			rawByName[a.Name] = plain
		}
	}

	selected := SelectNonDominatedSnapshots(all)
	merged := 0
	for _, sm := range selected {
		if _, err := m.Index.ApplySnapshotStream(rawByName[sm.AssetName]); err != nil {
			return merged, err
		}
		merged++
	}
	return merged, nil
}

func (m *Manager) replayEventsLocked(ctx context.Context) (applied, quarantined int, warnings []string, err error) {
	vols, err := m.Store.ListVolumes(ctx, MetaTagPrefix)
	if err != nil {
		return 0, 0, nil, err
	}
	nowMS := m.now().UnixMilli()
	maxDriftMS := m.maxDrift().Milliseconds()
	purgeFloor, err := m.Index.GetPurgeFloorHLC()
	if err != nil {
		return 0, 0, nil, err
	}

	// Collect all unsealed per-device event volumes (exclude meta-vault & meta-snap-*).
	var eventVols []storage.VolumeInfo
	for _, v := range vols {
		if v.Tag == VaultTag || strings.HasPrefix(v.Tag, SnapTagPrefix) {
			continue
		}
		sealed, serr := m.Index.IsVolumeSealed(v.Tag)
		if serr == nil && sealed {
			continue
		}
		eventVols = append(eventVols, v)
	}
	sort.Slice(eventVols, func(i, j int) bool { return eventVols[i].Tag < eventVols[j].Tag })

	type pendingAsset struct {
		volTag string
		name   string
		hlc    HLC
		devID  string
		seq    uint64
	}
	var toApply []pendingAsset

	for _, v := range eventVols {
		assets, err := m.Store.List(ctx, v.Tag)
		if err != nil {
			return applied, quarantined, warnings, err
		}
		for _, a := range assets {
			hlc, devID, seq, ok := ParseEventAssetName(a.Name)
			if !ok {
				continue
			}
			done, err := m.Index.HasAppliedEvent(devID, seq)
			if err != nil {
				return applied, quarantined, warnings, err
			}
			if done {
				continue
			}
			// Future clock skew quarantine guard.
			if hlc.WallMS > nowMS+maxDriftMS {
				_ = m.Index.QuarantineEvent(QuarantinedEvent{
					AssetName:  a.Name,
					ReleaseTag: v.Tag,
					DeviceID:   devID,
					Seq:        seq,
					HLC:        hlc,
					Reason:     "future_clock",
					Detail:     fmt.Sprintf("event wall_ms=%d > now_ms=%d + max_drift", hlc.WallMS, nowMS),
					DetectedAt: m.now().Unix(),
				})
				quarantined++
				warnings = append(warnings, fmt.Sprintf("quarantined future-clock event %s from %s", a.Name, devID))
				continue
			}
			if hlc.WallMS > nowMS+WarnClockDrift.Milliseconds() {
				warnings = append(warnings, fmt.Sprintf("clock drift warning on event %s (>5m ahead)", a.Name))
			}
			// PurgeFloorHLC quarantine guard against tombstone resurrection.
			if !purgeFloor.IsZero() && CompareHLC(hlc, purgeFloor) < 0 {
				_ = m.Index.QuarantineEvent(QuarantinedEvent{
					AssetName:  a.Name,
					ReleaseTag: v.Tag,
					DeviceID:   devID,
					Seq:        seq,
					HLC:        hlc,
					Reason:     "before_purge_floor",
					Detail:     fmt.Sprintf("event hlc=%d.%d < purge_floor=%d.%d", hlc.WallMS, hlc.Logical, purgeFloor.WallMS, purgeFloor.Logical),
					DetectedAt: m.now().Unix(),
				})
				quarantined++
				continue
			}
			toApply = append(toApply, pendingAsset{volTag: v.Tag, name: a.Name, hlc: hlc, devID: devID, seq: seq})
		}
	}

	sort.Slice(toApply, func(i, j int) bool {
		c := Compare(toApply[i].hlc, toApply[i].devID, toApply[j].hlc, toApply[j].devID)
		if c != 0 {
			return c < 0
		}
		return toApply[i].seq < toApply[j].seq
	})

	for _, pa := range toApply {
		rc, _, err := m.Store.Get(ctx, pa.volTag, pa.name)
		if err != nil {
			return applied, quarantined, warnings, err
		}
		enc, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			return applied, quarantined, warnings, err
		}
		plain, err := DecryptMetaBlob(m.Keyring, "meta", pa.name, enc, MaxEventPlainBytes)
		if err != nil {
			_ = m.Index.QuarantineEvent(QuarantinedEvent{
				AssetName:  pa.name,
				ReleaseTag: pa.volTag,
				DeviceID:   pa.devID,
				Seq:        pa.seq,
				HLC:        pa.hlc,
				Reason:     "corrupt",
				Detail:     err.Error(),
				DetectedAt: m.now().Unix(),
			})
			quarantined++
			continue
		}
		ev, err := DecodeEvent(plain)
		if err != nil {
			_ = m.Index.QuarantineEvent(QuarantinedEvent{
				AssetName:  pa.name,
				ReleaseTag: pa.volTag,
				DeviceID:   pa.devID,
				Seq:        pa.seq,
				HLC:        pa.hlc,
				Reason:     "corrupt",
				Detail:     err.Error(),
				DetectedAt: m.now().Unix(),
			})
			quarantined++
			continue
		}
		curHLC, err := m.Index.GetLocalHLC()
		if err != nil {
			return applied, quarantined, warnings, err
		}
		nextHLC, err := Observe(curHLC, ev.HLC, nowMS)
		if err != nil {
			return applied, quarantined, warnings, err
		}
		if err := m.Index.ApplyEvent(pa.name, pa.volTag, ev, nextHLC); err != nil {
			return applied, quarantined, warnings, err
		}
		applied++
	}
	return applied, quarantined, warnings, nil
}

func MetaVolumeTagPrefix(devID string) string {
	return fmt.Sprintf("meta-%s-", devID)
}

func (m *Manager) pickActiveMetaVolume(ctx context.Context, prefix string) (string, error) {
	vols, err := m.Store.ListVolumes(ctx, prefix)
	if err != nil {
		return "", err
	}
	maxNum := 0
	var activeTag string
	activeCount := 0
	for _, v := range vols {
		numStr := strings.TrimPrefix(v.Tag, prefix)
		num, err := strconv.Atoi(numStr)
		if err != nil {
			continue
		}
		if num > maxNum {
			maxNum = num
			activeTag = v.Tag
			activeCount = v.AssetCount
		}
	}
	if maxNum == 0 {
		tag := fmt.Sprintf("%s%05d", prefix, 1)
		if _, err := m.Store.EnsureVolume(ctx, tag); err != nil {
			return "", err
		}
		return tag, nil
	}
	if activeCount >= m.maxAssets() {
		tag := fmt.Sprintf("%s%05d", prefix, maxNum+1)
		if _, err := m.Store.EnsureVolume(ctx, tag); err != nil {
			return "", err
		}
		return tag, nil
	}
	return activeTag, nil
}

func writeFileAtomic(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".tmp-evt-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
