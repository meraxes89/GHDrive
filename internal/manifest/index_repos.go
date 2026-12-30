package manifest

import (
	"database/sql"
	"fmt"
	"strings"
)

// Narrow consumer interfaces so downstream packages (S6/S7/GUI/serve) depend
// on minimal capabilities instead of the full *Index handle.

type EntryReader interface {
	Get(logicalPath string) (FileEntry, bool, error)
	ListDir(parentPath string) ([]FileEntry, error)
	ListAll(includeTombstones bool) ([]FileEntry, error)
	ListLiveChildren(dirPath string) ([]FileEntry, error)
}

type OutboxStore interface {
	List() ([]OutboxRecord, error)
	Delete(seq uint64) error
	HasPending() (bool, error)
	UpdateError(seq uint64, msg string) error
	Record(r OutboxRecord) error
}

type TransferStore interface {
	Get(direction, logicalPath string) (TransferItem, bool, error)
	Upsert(it TransferItem) error
	Delete(direction, logicalPath string) error
}

// EntryRepo owns read queries over entries, entry_blob_refs, and blob_locations.
type EntryRepo struct{ db *sql.DB }

// Get returns the entry at logical path (including tombstones if present).
func (r *EntryRepo) Get(logicalPath string) (FileEntry, bool, error) {
	row := r.db.QueryRow(`
		SELECT path, kind, size, mode, mtime_ns, content_hash, chunk_algo, refs_blob, hlc_packed, device_id
		FROM entries WHERE path = ?
	`, logicalPath)
	e, err := scanEntry(row)
	if err == sql.ErrNoRows {
		return FileEntry{}, false, nil
	}
	if err != nil {
		return FileEntry{}, false, err
	}
	return e, true, nil
}

// ListDir returns live direct children under parentPath ("" for root).
func (r *EntryRepo) ListDir(parentPath string) ([]FileEntry, error) {
	rows, err := r.db.Query(`
		SELECT path, kind, size, mode, mtime_ns, content_hash, chunk_algo, refs_blob, hlc_packed, device_id
		FROM entries WHERE parent_path = ? AND kind != 2
		ORDER BY kind, name
	`, parentPath)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEntries(rows)
}

// ListAll returns all entries (optionally including tombstones) ordered by path.
func (r *EntryRepo) ListAll(includeTombstones bool) ([]FileEntry, error) {
	q := `SELECT path, kind, size, mode, mtime_ns, content_hash, chunk_algo, refs_blob, hlc_packed, device_id FROM entries`
	if !includeTombstones {
		q += ` WHERE kind != 2`
	}
	q += ` ORDER BY path`
	rows, err := r.db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEntries(rows)
}

// ListLiveChildren returns live descendants strictly under dirPath+"/" without LIKE.
func (r *EntryRepo) ListLiveChildren(dirPath string) ([]FileEntry, error) {
	prefix := dirPath + "/"
	hi := prefix[:len(prefix)-1] + string(byte('/')+1)
	rows, err := r.db.Query(`
		SELECT path, kind, size, mode, mtime_ns, content_hash, chunk_algo, refs_blob, hlc_packed, device_id
		FROM entries WHERE path >= ? AND path < ? AND kind != 2
		ORDER BY path
	`, prefix, hi)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEntries(rows)
}

// FindBySubstring returns live entries whose logical path contains substr (case-sensitive).
func (r *EntryRepo) FindBySubstring(substr string) ([]FileEntry, error) {
	all, err := r.ListAll(false)
	if err != nil {
		return nil, err
	}
	if substr == "" {
		return all, nil
	}
	var out []FileEntry
	for _, e := range all {
		if strings.Contains(e.Path, substr) {
			out = append(out, e)
		}
	}
	return out, nil
}

// ValidateTreeConflicts checks all live entries for file-vs-descendant collisions.
func (r *EntryRepo) ValidateTreeConflicts() ([]TreeConflict, error) {
	live, err := r.ListAll(false)
	if err != nil {
		return nil, err
	}
	return DetectTreeConflicts(live), nil
}

// GetBlobLocations returns all known release tags holding blobID.
func (r *EntryRepo) GetBlobLocations(blobID [32]byte) ([]BlobRecord, error) {
	rows, err := r.db.Query(`
		SELECT blob_id, release_tag, enc_size, plain_size, kind, hlc_packed, device_id, gc_state, gc_marked_hlc, gc_hlc, gc_device_id
		FROM blob_locations WHERE blob_id = ? ORDER BY release_tag
	`, blobID[:])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBlobs(rows)
}

// ListAllBlobs returns every known (blob_id, release_tag) row.
func (r *EntryRepo) ListAllBlobs() ([]BlobRecord, error) {
	rows, err := r.db.Query(`
		SELECT blob_id, release_tag, enc_size, plain_size, kind, hlc_packed, device_id, gc_state, gc_marked_hlc, gc_hlc, gc_device_id
		FROM blob_locations ORDER BY blob_id, release_tag
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBlobs(rows)
}

// IsBlobReferenced returns true if at least one live entry references blobID.
func (r *EntryRepo) IsBlobReferenced(blobID [32]byte) (bool, error) {
	var one int
	err := r.db.QueryRow(`SELECT 1 FROM entry_blob_refs WHERE blob_id = ? LIMIT 1`, blobID[:]).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// LookupLiveBlobLocation returns one BlobGCLive location for blobID, if any.
func (r *EntryRepo) LookupLiveBlobLocation(blobID [32]byte) (BlobRecord, bool, error) {
	rows, err := r.db.Query(`
		SELECT blob_id, release_tag, enc_size, plain_size, kind, hlc_packed, device_id,
		       gc_state, gc_marked_hlc, gc_hlc, gc_device_id
		FROM blob_locations
		WHERE blob_id = ? AND gc_state = ?
		ORDER BY release_tag ASC
		LIMIT 1`, blobID[:], BlobGCLive)
	if err != nil {
		return BlobRecord{}, false, err
	}
	defer rows.Close()
	list, err := scanBlobs(rows)
	if err != nil {
		return BlobRecord{}, false, err
	}
	if len(list) == 0 {
		return BlobRecord{}, false, nil
	}
	return list[0], true, nil
}

// LookupLiveEntryByHash returns a live KindFile entry matching hash whose
// referenced blobs all have at least one BlobGCLive location.
func (r *EntryRepo) LookupLiveEntryByHash(hash [32]byte) (FileEntry, bool, error) {
	rows, err := r.db.Query(`
		SELECT path, kind, size, mode, mtime_ns, content_hash, chunk_algo, refs_blob, hlc_packed, device_id
		FROM entries
		WHERE content_hash = ? AND kind = ?
		ORDER BY hlc_packed DESC
		LIMIT 8`, hash[:], KindFile)
	if err != nil {
		return FileEntry{}, false, err
	}
	entries, err := scanEntries(rows)
	_ = rows.Close()
	if err != nil {
		return FileEntry{}, false, err
	}
	for _, e := range entries {
		if e.Size == 0 {
			return e, true, nil
		}
		allLive := true
		for _, ref := range e.Refs {
			_, ok, lerr := r.LookupLiveBlobLocation(ref.BlobID)
			if lerr != nil {
				return FileEntry{}, false, lerr
			}
			if !ok {
				allLive = false
				break
			}
		}
		if allLive && len(e.Refs) > 0 {
			return e, true, nil
		}
	}
	return FileEntry{}, false, nil
}

// ProtectedBlobIDs returns the union of blob IDs referenced by live entries
// (entry_blob_refs) and in-flight transfer_queue rows.
func (r *EntryRepo) ProtectedBlobIDs() (map[[32]byte]struct{}, error) {
	out := make(map[[32]byte]struct{})

	rows, err := r.db.Query(`SELECT DISTINCT blob_id FROM entry_blob_refs`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if len(raw) == 32 {
			var id [32]byte
			copy(id[:], raw)
			out[id] = struct{}{}
		}
	}
	_ = rows.Close()

	trows, err := r.db.Query(`SELECT refs_blob, done_chunks_blob FROM transfer_queue WHERE state != 'committed'`)
	if err != nil {
		return nil, err
	}
	for trows.Next() {
		var refsRaw, doneRaw []byte
		if err := trows.Scan(&refsRaw, &doneRaw); err != nil {
			_ = trows.Close()
			return nil, err
		}
		for _, blob := range [][]byte{refsRaw, doneRaw} {
			if len(blob) == 0 {
				continue
			}
			if refs, derr := DecodeRefs(blob); derr == nil {
				for _, ref := range refs {
					out[ref.BlobID] = struct{}{}
				}
				continue
			}
			if ids := extractCheckpointBlobIDs(blob); len(ids) > 0 {
				for _, id := range ids {
					out[id] = struct{}{}
				}
			}
		}
	}
	_ = trows.Close()
	return out, nil
}

// OutboxRepo owns durable local outbox_events persistence.
type OutboxRepo struct{ db *sql.DB }

// List returns all pending/uploaded outbox records ordered by seq.
func (r *OutboxRepo) List() ([]OutboxRecord, error) {
	rows, err := r.db.Query(`
		SELECT seq, asset_name, release_tag, hlc_packed, enc_path, enc_size, state, created_at, last_error
		FROM outbox_events ORDER BY seq
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxRecord
	for rows.Next() {
		var rec OutboxRecord
		var hp int64
		if err := rows.Scan(&rec.Seq, &rec.AssetName, &rec.ReleaseTag, &hp, &rec.EncPath, &rec.EncSize, &rec.State, &rec.CreatedAt, &rec.LastError); err != nil {
			return nil, err
		}
		rec.HLC, _ = UnpackHLC(uint64(hp))
		out = append(out, rec)
	}
	return out, rows.Err()
}

// Delete removes a committed outbox row.
func (r *OutboxRepo) Delete(seq uint64) error {
	_, err := r.db.Exec(`DELETE FROM outbox_events WHERE seq = ?`, seq)
	return err
}

// HasPending reports whether any outbox rows remain.
func (r *OutboxRepo) HasPending() (bool, error) {
	var one int
	err := r.db.QueryRow(`SELECT 1 FROM outbox_events LIMIT 1`).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// UpdateError records the latest upload failure message for an outbox entry.
func (r *OutboxRepo) UpdateError(seq uint64, msg string) error {
	_, err := r.db.Exec(`UPDATE outbox_events SET last_error = ? WHERE seq = ?`, msg, seq)
	return err
}

// Record atomically inserts an outbox row and bumps meta_state last_seq & local_hlc.
func (r *OutboxRepo) Record(rec OutboxRecord) error {
	hp, err := rec.HLC.PackInt64()
	if err != nil {
		return err
	}
	hx, err := rec.HLC.Hex()
	if err != nil {
		return err
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`
		INSERT INTO outbox_events(seq, asset_name, release_tag, hlc_packed, enc_path, enc_size, state, created_at, last_error)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, '')
	`, rec.Seq, rec.AssetName, rec.ReleaseTag, hp, rec.EncPath, rec.EncSize, rec.State, rec.CreatedAt); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		INSERT INTO meta_state(key, value) VALUES('last_seq', ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value
	`, fmt.Sprintf("%d", rec.Seq)); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		INSERT INTO meta_state(key, value) VALUES('local_hlc', ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value
	`, hx); err != nil {
		return err
	}
	return tx.Commit()
}

// TransferRepo owns resumable transfer_queue persistence.
type TransferRepo struct{ db *sql.DB }

// Get fetches a transfer_queue row by (direction, logicalPath).
func (r *TransferRepo) Get(direction, logicalPath string) (TransferItem, bool, error) {
	row := r.db.QueryRow(`
		SELECT direction, local_path, logical_path, state, size, mtime_ns, content_hash,
		       chunk_size, part_path, part_mtime_ns, done_chunks_blob, staged_pack_id,
		       refs_blob, error, updated_at
		FROM transfer_queue
		WHERE direction = ? AND logical_path = ?`, direction, logicalPath)
	var it TransferItem
	var hashRaw []byte
	var staged sql.NullString
	err := row.Scan(
		&it.Direction, &it.LocalPath, &it.LogicalPath, &it.State, &it.Size, &it.ModTimeNS,
		&hashRaw, &it.ChunkSize, &it.PartPath, &it.PartModTimeNS, &it.DoneChunksBlob,
		&staged, &it.RefsBlob, &it.Error, &it.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return TransferItem{}, false, nil
	}
	if err != nil {
		return TransferItem{}, false, err
	}
	if len(hashRaw) == 32 {
		copy(it.ContentHash[:], hashRaw)
		it.HasHash = true
	}
	if staged.Valid {
		it.StagedPackID = staged.String
	}
	return it, true, nil
}

// Upsert inserts or replaces a transfer_queue row.
func (r *TransferRepo) Upsert(it TransferItem) error {
	var hashParam any
	if it.HasHash {
		h := make([]byte, 32)
		copy(h, it.ContentHash[:])
		hashParam = h
	}
	updatedAt := it.UpdatedAt
	if updatedAt == 0 {
		updatedAt = nowUnix()
	}
	dir := it.Direction
	if dir == "" {
		dir = "upload"
	}
	_, err := r.db.Exec(`
		INSERT INTO transfer_queue(
			direction, local_path, logical_path, state, size, mtime_ns, content_hash,
			chunk_size, part_path, part_mtime_ns, done_chunks_blob, staged_pack_id,
			refs_blob, error, updated_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(direction, logical_path) DO UPDATE SET
			local_path=excluded.local_path,
			state=excluded.state,
			size=excluded.size,
			mtime_ns=excluded.mtime_ns,
			content_hash=excluded.content_hash,
			chunk_size=excluded.chunk_size,
			part_path=excluded.part_path,
			part_mtime_ns=excluded.part_mtime_ns,
			done_chunks_blob=excluded.done_chunks_blob,
			staged_pack_id=excluded.staged_pack_id,
			refs_blob=excluded.refs_blob,
			error=excluded.error,
			updated_at=excluded.updated_at
	`, dir, it.LocalPath, it.LogicalPath, it.State, it.Size, it.ModTimeNS, hashParam,
		it.ChunkSize, it.PartPath, it.PartModTimeNS, it.DoneChunksBlob, it.StagedPackID,
		it.RefsBlob, it.Error, updatedAt)
	return err
}

// Delete removes a transfer_queue row by (direction, logicalPath).
func (r *TransferRepo) Delete(direction, logicalPath string) error {
	_, err := r.db.Exec(`DELETE FROM transfer_queue WHERE direction = ? AND logical_path = ?`, direction, logicalPath)
	return err
}

// AddBlobs is a small test/S7 helper inserting an upload transfer_queue row.
func (r *TransferRepo) AddBlobs(localPath, logicalPath, state string, refsBlob, doneChunksBlob []byte) error {
	_, err := r.db.Exec(`
		INSERT INTO transfer_queue(direction, local_path, logical_path, state, size, mtime_ns, refs_blob, done_chunks_blob, updated_at)
		VALUES('upload', ?, ?, ?, 0, 0, ?, ?, ?)
		ON CONFLICT(direction, logical_path) DO UPDATE SET state=excluded.state, refs_blob=excluded.refs_blob, done_chunks_blob=excluded.done_chunks_blob, updated_at=excluded.updated_at
	`, localPath, logicalPath, state, refsBlob, doneChunksBlob, nowUnix())
	return err
}

// QuarantineRepo owns quarantined_events persistence.
type QuarantineRepo struct{ db *sql.DB }

// Record persists a skipped event in quarantined_events.
func (r *QuarantineRepo) Record(q QuarantinedEvent) error {
	hp, err := q.HLC.PackInt64()
	if err != nil {
		return err
	}
	_, err = r.db.Exec(`
		INSERT INTO quarantined_events(asset_name, release_tag, device_id, seq, hlc_packed, reason, detail, detected_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(asset_name) DO UPDATE SET reason=excluded.reason, detail=excluded.detail, detected_at=excluded.detected_at
	`, q.AssetName, q.ReleaseTag, q.DeviceID, q.Seq, hp, q.Reason, q.Detail, q.DetectedAt)
	return err
}

// List returns all quarantined events ordered by detection time.
func (r *QuarantineRepo) List() ([]QuarantinedEvent, error) {
	rows, err := r.db.Query(`SELECT asset_name, release_tag, device_id, seq, hlc_packed, reason, detail, detected_at FROM quarantined_events ORDER BY detected_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuarantinedEvent
	for rows.Next() {
		var q QuarantinedEvent
		var hp int64
		if err := rows.Scan(&q.AssetName, &q.ReleaseTag, &q.DeviceID, &q.Seq, &hp, &q.Reason, &q.Detail, &q.DetectedAt); err != nil {
			return nil, err
		}
		q.HLC, _ = UnpackHLC(uint64(hp))
		out = append(out, q)
	}
	return out, rows.Err()
}
