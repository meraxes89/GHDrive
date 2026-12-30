package manifest

import "database/sql"

// OutboxRecord tracks an immutable encrypted local event awaiting upload.
type OutboxRecord struct {
	Seq        uint64
	AssetName  string
	ReleaseTag string
	HLC        HLC
	EncPath    string
	EncSize    int64
	State      string // "pending" | "uploaded"
	CreatedAt  int64
	LastError  string
}

// QuarantinedEvent records a skipped event (future_clock / before_purge_floor / corrupt).
type QuarantinedEvent struct {
	AssetName  string
	ReleaseTag string
	DeviceID   string
	Seq        uint64
	HLC        HLC
	Reason     string
	Detail     string
	DetectedAt int64
}

// TransferItem describes a resumable upload or download row in transfer_queue.
type TransferItem struct {
	Direction      string // "upload" | "download"
	LocalPath      string
	LogicalPath    string
	State          string
	Size           int64
	ModTimeNS      int64
	ContentHash    [32]byte
	HasHash        bool
	ChunkSize      int64
	PartPath       string
	PartModTimeNS  int64
	DoneChunksBlob []byte
	StagedPackID   string
	RefsBlob       []byte
	Error          string
	UpdatedAt      int64
}

// extractCheckpointBlobIDs reads blob_id[32] entries from a GHC1 ChunkCheckpoint
// without importing internal/engine (keeps dependency DAG acyclic).
func extractCheckpointBlobIDs(raw []byte) [][32]byte {
	if len(raw) < 60 || string(raw[:4]) != "GHC1" || raw[4] != 1 {
		return nil
	}
	count := int(uint32(raw[56]) | uint32(raw[57])<<8 | uint32(raw[58])<<16 | uint32(raw[59])<<24)
	off := 60
	var out [][32]byte
	for i := 0; i < count; i++ {
		if off+63 > len(raw) {
			break
		}
		var id [32]byte
		copy(id[:], raw[off+4:off+36])
		out = append(out, id)
		tagLen := int(uint16(raw[off+61]) | uint16(raw[off+62])<<8)
		off += 63 + tagLen + 8
	}
	return out
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanEntry(rs rowScanner) (FileEntry, error) {
	var e FileEntry
	var kind int
	var ch []byte
	var refsRaw []byte
	var hp int64
	if err := rs.Scan(&e.Path, &kind, &e.Size, &e.Mode, &e.ModTimeNS, &ch, &e.ChunkAlgo, &refsRaw, &hp, &e.DeviceID); err != nil {
		return FileEntry{}, err
	}
	e.Kind = EntryKind(kind)
	copy(e.ContentHash[:], ch)
	if e.Kind == KindFile {
		refs, err := DecodeRefs(refsRaw)
		if err != nil {
			return FileEntry{}, err
		}
		e.Refs = refs
	}
	h, err := UnpackHLC(uint64(hp))
	if err != nil {
		return FileEntry{}, err
	}
	e.HLC = h
	return e, nil
}

func scanEntries(rows *sql.Rows) ([]FileEntry, error) {
	var out []FileEntry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func scanBlobs(rows *sql.Rows) ([]BlobRecord, error) {
	var out []BlobRecord
	for rows.Next() {
		var b BlobRecord
		var id []byte
		var kind int
		var hp int64
		var gcState int
		var gcMarked, gcHLC int64
		if err := rows.Scan(&id, &b.ReleaseTag, &b.EncSize, &b.PlainSize, &kind, &hp, &b.DeviceID, &gcState, &gcMarked, &gcHLC, &b.GCDeviceID); err != nil {
			return nil, err
		}
		copy(b.BlobID[:], id)
		b.Kind = BlobKind(kind)
		b.CreatedHLC, _ = UnpackHLC(uint64(hp))
		b.GCState = BlobGCState(gcState)
		b.GCMarkedHLC, _ = UnpackHLC(uint64(gcMarked))
		b.GCHLC, _ = UnpackHLC(uint64(gcHLC))
		out = append(out, b)
	}
	return out, rows.Err()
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
