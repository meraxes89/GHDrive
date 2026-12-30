package manifest

import (
	"database/sql"
	"fmt"
	"time"
)

func nowUnix() int64 { return time.Now().Unix() }

// BatchEventItem represents one validated event to apply inside a batched SQLite txn.
type BatchEventItem struct {
	AssetName  string
	ReleaseTag string
	Event      *Event
}

// ApplyEvent atomically applies a validated Event, updates entries,
// blob_locations, entry_blob_refs, applied_events, and optionally local_hlc.
func (idx *Index) ApplyEvent(assetName, releaseTag string, ev *Event, newLocalHLC HLC) error {
	if err := ValidateEvent(ev); err != nil {
		return err
	}
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := applyEventTx(tx, assetName, releaseTag, ev); err != nil {
		return err
	}
	if !newLocalHLC.IsZero() {
		hx, err := newLocalHLC.Hex()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(
			`INSERT INTO meta_state(key, value) VALUES('local_hlc', ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			hx,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ApplyEventBatch atomically applies multiple validated events in a single
// SQLite transaction (idempotent per (device_id, seq)) and advances local_hlc once.
func (idx *Index) ApplyEventBatch(items []BatchEventItem, newLocalHLC HLC) error {
	if len(items) == 0 {
		return nil
	}
	for _, it := range items {
		if err := ValidateEvent(it.Event); err != nil {
			return err
		}
	}
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, it := range items {
		if err := applyEventTx(tx, it.AssetName, it.ReleaseTag, it.Event); err != nil {
			return err
		}
	}
	if !newLocalHLC.IsZero() {
		hx, err := newLocalHLC.Hex()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(
			`INSERT INTO meta_state(key, value) VALUES('local_hlc', ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			hx,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func applyEventTx(tx *sql.Tx, assetName, releaseTag string, ev *Event) error {
	hp, err := ev.HLC.PackInt64()
	if err != nil {
		return err
	}
	// Idempotent check inside tx.
	var exists int
	err = tx.QueryRow(`SELECT 1 FROM applied_events WHERE device_id = ? AND seq = ?`, ev.DeviceID, ev.Seq).Scan(&exists)
	if err == nil {
		return nil
	}
	if err != sql.ErrNoRows {
		return err
	}

	for _, op := range ev.Ops {
		switch op.Kind {
		case OpPut:
			for _, b := range op.InlineBlobs {
				if err := upsertBlobTx(tx, b); err != nil {
					return err
				}
			}
			entry := FileEntry{
				Path:        op.Path,
				Kind:        op.EntryKind,
				Size:        op.Size,
				Mode:        op.Mode,
				ModTimeNS:   op.ModTimeNS,
				ContentHash: op.ContentHash,
				ChunkAlgo:   op.ChunkAlgo,
				Refs:        op.Refs,
				HLC:         ev.HLC,
				DeviceID:    ev.DeviceID,
			}
			if err := applyEntryLWW(tx, entry); err != nil {
				return err
			}
		case OpDelete:
			tomb := FileEntry{
				Path:     op.Path,
				Kind:     KindTombstone,
				HLC:      ev.HLC,
				DeviceID: ev.DeviceID,
			}
			if err := applyEntryLWW(tx, tomb); err != nil {
				return err
			}
		case OpMove:
			for _, b := range op.InlineBlobs {
				if err := upsertBlobTx(tx, b); err != nil {
					return err
				}
			}
			// Strictly apply tombstone(OldPath) before upsert(Path).
			tomb := FileEntry{
				Path:     op.OldPath,
				Kind:     KindTombstone,
				HLC:      ev.HLC,
				DeviceID: ev.DeviceID,
			}
			if err := applyEntryLWW(tx, tomb); err != nil {
				return err
			}
			moved := FileEntry{
				Path:        op.Path,
				Kind:        op.EntryKind,
				Size:        op.Size,
				Mode:        op.Mode,
				ModTimeNS:   op.ModTimeNS,
				ContentHash: op.ContentHash,
				ChunkAlgo:   op.ChunkAlgo,
				Refs:        op.Refs,
				HLC:         ev.HLC,
				DeviceID:    ev.DeviceID,
			}
			if err := applyEntryLWW(tx, moved); err != nil {
				return err
			}
		case OpBlobState:
			if err := applyBlobStateLWW(tx, op.BlobID, op.ReleaseTag, op.BlobState, ev.HLC, ev.DeviceID); err != nil {
				return err
			}
		}
	}

	if _, err := tx.Exec(
		`INSERT INTO applied_events(asset_name, release_tag, device_id, seq, hlc_packed, applied_at) VALUES(?, ?, ?, ?, ?, ?)`,
		assetName, releaseTag, ev.DeviceID, ev.Seq, hp, nowUnix(),
	); err != nil {
		return err
	}
	return nil
}

// ApplySnapshotStream merges a decoded snapshot's entries, blobs, PurgeFloorHLC,
// and IncludedSeq inside a single SQLite transaction.
func (idx *Index) ApplySnapshotStream(raw []byte) (SnapHeader, error) {
	tx, err := idx.db.Begin()
	if err != nil {
		return SnapHeader{}, err
	}
	defer func() { _ = tx.Rollback() }()

	hdr, err := StreamSnapshot(
		raw,
		func(e FileEntry) error {
			return applyEntryLWW(tx, e)
		},
		func(b BlobRecord) error {
			return upsertBlobTx(tx, b)
		},
	)
	if err != nil {
		return SnapHeader{}, err
	}

	now := nowUnix()
	ch, _ := hdr.CreatedHLC.PackInt64()
	for dev, ranges := range hdr.IncludedSeq {
		for _, rg := range ranges {
			for seq := rg.Lo; seq <= rg.Hi; seq++ {
				asset := fmt.Sprintf("snapinc_%s_%012x", dev, seq)
				if _, err := tx.Exec(
					`INSERT OR IGNORE INTO applied_events(asset_name, release_tag, device_id, seq, hlc_packed, applied_at) VALUES(?, ?, ?, ?, ?, ?)`,
					asset, SnapTagPrefix+"merged", dev, seq, ch, now,
				); err != nil {
					return SnapHeader{}, err
				}
			}
		}
	}

	if !hdr.PurgeFloorHLC.IsZero() {
		curFloor, _ := getPurgeFloorTx(tx)
		if CompareHLC(hdr.PurgeFloorHLC, curFloor) > 0 {
			hx, _ := hdr.PurgeFloorHLC.Hex()
			if _, err := tx.Exec(
				`INSERT INTO meta_state(key, value) VALUES('purge_floor_hlc', ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
				hx,
			); err != nil {
				return SnapHeader{}, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return SnapHeader{}, err
	}
	return hdr, nil
}

func getPurgeFloorTx(tx *sql.Tx) (HLC, error) {
	var v string
	err := tx.QueryRow(`SELECT value FROM meta_state WHERE key = 'purge_floor_hlc'`).Scan(&v)
	if err == sql.ErrNoRows || v == "" {
		return HLC{}, nil
	}
	if err != nil {
		return HLC{}, err
	}
	return ParseHLCHex(v)
}

func applyEntryLWW(tx *sql.Tx, in FileEntry) error {
	var curHLCInt int64
	var curDev string
	err := tx.QueryRow(`SELECT hlc_packed, device_id FROM entries WHERE path = ?`, in.Path).Scan(&curHLCInt, &curDev)
	if err == nil {
		curHLC, uerr := UnpackHLC(uint64(curHLCInt))
		if uerr != nil {
			return uerr
		}
		if !ShouldWin(in.HLC, in.DeviceID, curHLC, curDev) {
			return nil
		}
	} else if err != sql.ErrNoRows {
		return err
	}

	parent, name := SplitParentName(in.Path)
	inHLCInt, err := in.HLC.PackInt64()
	if err != nil {
		return err
	}
	var refsBlob []byte
	if in.Kind == KindFile {
		refsBlob = EncodeRefs(in.Refs)
	} else {
		refsBlob = []byte{RefsBlobVersion}
	}

	if _, err := tx.Exec(`
		INSERT INTO entries(path, parent_path, name, kind, size, mode, mtime_ns, content_hash, chunk_algo, refs_blob, hlc_packed, device_id)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET
			parent_path=excluded.parent_path,
			name=excluded.name,
			kind=excluded.kind,
			size=excluded.size,
			mode=excluded.mode,
			mtime_ns=excluded.mtime_ns,
			content_hash=excluded.content_hash,
			chunk_algo=excluded.chunk_algo,
			refs_blob=excluded.refs_blob,
			hlc_packed=excluded.hlc_packed,
			device_id=excluded.device_id
	`, in.Path, parent, name, int(in.Kind), in.Size, in.Mode, in.ModTimeNS, in.ContentHash[:], in.ChunkAlgo, refsBlob, inHLCInt, in.DeviceID); err != nil {
		return err
	}

	// Keep entry_blob_refs reverse index strictly synchronized.
	if _, err := tx.Exec(`DELETE FROM entry_blob_refs WHERE path = ?`, in.Path); err != nil {
		return err
	}
	if in.Kind == KindFile {
		seen := make(map[[32]byte]struct{}, len(in.Refs))
		for _, r := range in.Refs {
			if _, ok := seen[r.BlobID]; ok {
				continue
			}
			seen[r.BlobID] = struct{}{}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO entry_blob_refs(blob_id, path) VALUES(?, ?)`, r.BlobID[:], in.Path); err != nil {
				return err
			}
		}
	}
	return nil
}

func upsertBlobTx(tx *sql.Tx, b BlobRecord) error {
	hp, err := b.CreatedHLC.PackInt64()
	if err != nil {
		return err
	}
	mh, _ := b.GCMarkedHLC.PackInt64()
	gh, _ := b.GCHLC.PackInt64()
	_, err = tx.Exec(`
		INSERT INTO blob_locations(blob_id, release_tag, enc_size, plain_size, kind, hlc_packed, device_id, gc_state, gc_marked_hlc, gc_hlc, gc_device_id)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(blob_id, release_tag) DO NOTHING
	`, b.BlobID[:], b.ReleaseTag, b.EncSize, b.PlainSize, int(b.Kind), hp, b.DeviceID, int(b.GCState), mh, gh, b.GCDeviceID)
	return err
}

func applyBlobStateLWW(tx *sql.Tx, blobID [32]byte, releaseTag string, state BlobGCState, evHLC HLC, evDev string) error {
	var curGCHLCInt int64
	var curGCDev string
	err := tx.QueryRow(`SELECT gc_hlc, gc_device_id FROM blob_locations WHERE blob_id = ? AND release_tag = ?`, blobID[:], releaseTag).Scan(&curGCHLCInt, &curGCDev)
	if err == sql.ErrNoRows {
		evHP, herr := evHLC.PackInt64()
		if herr != nil {
			return herr
		}
		var marked int64
		if state == BlobGCRetiring {
			marked = evHP
		}
		_, err = tx.Exec(`
			INSERT INTO blob_locations(blob_id, release_tag, enc_size, plain_size, kind, hlc_packed, device_id, gc_state, gc_marked_hlc, gc_hlc, gc_device_id)
			VALUES(?, ?, 0, 0, 0, ?, ?, ?, ?, ?, ?)
		`, blobID[:], releaseTag, evHP, evDev, int(state), marked, evHP, evDev)
		return err
	}
	if err != nil {
		return err
	}
	curHLC, uerr := UnpackHLC(uint64(curGCHLCInt))
	if uerr != nil {
		return uerr
	}
	if !curHLC.IsZero() && !ShouldWin(evHLC, evDev, curHLC, curGCDev) {
		return nil
	}
	evHP, herr := evHLC.PackInt64()
	if herr != nil {
		return herr
	}
	var marked int64
	if state == BlobGCRetiring {
		marked = evHP
	}
	_, err = tx.Exec(`
		UPDATE blob_locations
		SET gc_state = ?, gc_marked_hlc = ?, gc_hlc = ?, gc_device_id = ?
		WHERE blob_id = ? AND release_tag = ?
	`, int(state), marked, evHP, evDev, blobID[:], releaseTag)
	return err
}
