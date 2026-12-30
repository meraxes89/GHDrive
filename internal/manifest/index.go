package manifest

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const CurrentSchemaVersion = 3

const schemaDDL = `
CREATE TABLE IF NOT EXISTS meta_state (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS applied_events (
	asset_name   TEXT PRIMARY KEY,
	release_tag  TEXT NOT NULL,
	device_id    TEXT NOT NULL,
	seq          INTEGER NOT NULL,
	hlc_packed   INTEGER NOT NULL,
	applied_at   INTEGER NOT NULL,
	UNIQUE(device_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_applied_dev_seq ON applied_events(device_id, seq);

CREATE TABLE IF NOT EXISTS quarantined_events (
	asset_name   TEXT PRIMARY KEY,
	release_tag  TEXT NOT NULL,
	device_id    TEXT NOT NULL,
	seq          INTEGER NOT NULL,
	hlc_packed   INTEGER NOT NULL,
	reason       TEXT NOT NULL,
	detail       TEXT NOT NULL,
	detected_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS sealed_volumes (
	release_tag  TEXT PRIMARY KEY,
	device_id    TEXT NOT NULL,
	max_seq      INTEGER NOT NULL,
	sealed_at    INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS entries (
	path         TEXT PRIMARY KEY,
	parent_path  TEXT NOT NULL,
	name         TEXT NOT NULL,
	kind         INTEGER NOT NULL,
	size         INTEGER NOT NULL,
	mode         INTEGER NOT NULL,
	mtime_ns     INTEGER NOT NULL,
	content_hash BLOB NOT NULL,
	chunk_algo   TEXT NOT NULL,
	refs_blob    BLOB NOT NULL,
	hlc_packed   INTEGER NOT NULL,
	device_id    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_entries_parent_live ON entries(parent_path, kind, name) WHERE kind != 2;
CREATE INDEX IF NOT EXISTS idx_entries_hash ON entries(content_hash) WHERE kind = 0;

CREATE TABLE IF NOT EXISTS blob_locations (
	blob_id      BLOB NOT NULL,
	release_tag  TEXT NOT NULL,
	enc_size     INTEGER NOT NULL,
	plain_size   INTEGER NOT NULL,
	kind         INTEGER NOT NULL,
	hlc_packed   INTEGER NOT NULL,
	device_id    TEXT NOT NULL,
	gc_state     INTEGER NOT NULL DEFAULT 0,
	gc_marked_hlc INTEGER NOT NULL DEFAULT 0,
	gc_hlc       INTEGER NOT NULL DEFAULT 0,
	gc_device_id TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (blob_id, release_tag)
);
CREATE INDEX IF NOT EXISTS idx_blob_loc_release ON blob_locations(release_tag);

CREATE TABLE IF NOT EXISTS entry_blob_refs (
	blob_id      BLOB NOT NULL,
	path         TEXT NOT NULL,
	PRIMARY KEY (blob_id, path)
);

CREATE TABLE IF NOT EXISTS outbox_events (
	seq          INTEGER PRIMARY KEY,
	asset_name   TEXT NOT NULL UNIQUE,
	release_tag  TEXT NOT NULL,
	hlc_packed   INTEGER NOT NULL,
	enc_path     TEXT NOT NULL,
	enc_size     INTEGER NOT NULL,
	state        TEXT NOT NULL,
	created_at   INTEGER NOT NULL,
	last_error   TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS transfer_queue (
	id                 INTEGER PRIMARY KEY AUTOINCREMENT,
	direction          TEXT NOT NULL DEFAULT 'upload',
	local_path         TEXT NOT NULL,
	logical_path       TEXT NOT NULL,
	state              TEXT NOT NULL,
	size               INTEGER NOT NULL,
	mtime_ns           INTEGER NOT NULL,
	content_hash       BLOB,
	chunk_size         INTEGER NOT NULL DEFAULT 0,
	part_path          TEXT NOT NULL DEFAULT '',
	part_mtime_ns      INTEGER NOT NULL DEFAULT 0,
	done_chunks_blob   BLOB,
	staged_pack_id     TEXT,
	refs_blob          BLOB,
	error              TEXT NOT NULL DEFAULT '',
	updated_at         INTEGER NOT NULL,
	UNIQUE(direction, logical_path)
);
`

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

// Index is the pure-Go modernc.org/sqlite local manifest cache.
type Index struct {
	db   *sql.DB
	path string
}

// OpenIndex opens (or creates and migrates) index.db inside stateDir with
// all PRAGMAs configured in the DSN URI.
func OpenIndex(stateDir string) (*Index, error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(stateDir, "index.db")
	dsn := "file:" + url.PathEscape(dbPath) +
		"?_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=foreign_keys(1)" +
		"&_pragma=temp_store(MEMORY)" +
		"&_pragma=cache_size(-32768)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)

	var userVer int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&userVer); err != nil {
		_ = db.Close()
		return nil, err
	}
	if userVer > CurrentSchemaVersion {
		_ = db.Close()
		return nil, fmt.Errorf("%w: db user_version=%d > supported=%d", ErrSchemaVersion, userVer, CurrentSchemaVersion)
	}
	if userVer < CurrentSchemaVersion {
		tx, err := db.Begin()
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		if userVer == 0 {
			if _, err := tx.Exec(schemaDDL); err != nil {
				_ = tx.Rollback()
				_ = db.Close()
				return nil, err
			}
		} else {
			if userVer < 2 {
				alters := []string{
					`ALTER TABLE blob_locations ADD COLUMN gc_state INTEGER NOT NULL DEFAULT 0`,
					`ALTER TABLE blob_locations ADD COLUMN gc_marked_hlc INTEGER NOT NULL DEFAULT 0`,
					`ALTER TABLE blob_locations ADD COLUMN gc_hlc INTEGER NOT NULL DEFAULT 0`,
					`ALTER TABLE blob_locations ADD COLUMN gc_device_id TEXT NOT NULL DEFAULT ''`,
				}
				for _, q := range alters {
					if _, err := tx.Exec(q); err != nil {
						_ = tx.Rollback()
						_ = db.Close()
						return nil, err
					}
				}
			}
			if userVer < 3 {
				mig := []string{
					`CREATE INDEX IF NOT EXISTS idx_entries_hash ON entries(content_hash) WHERE kind = 0`,
					`CREATE TABLE IF NOT EXISTS transfer_queue_v3 (
						id                 INTEGER PRIMARY KEY AUTOINCREMENT,
						direction          TEXT NOT NULL DEFAULT 'upload',
						local_path         TEXT NOT NULL,
						logical_path       TEXT NOT NULL,
						state              TEXT NOT NULL,
						size               INTEGER NOT NULL,
						mtime_ns           INTEGER NOT NULL,
						content_hash       BLOB,
						chunk_size         INTEGER NOT NULL DEFAULT 0,
						part_path          TEXT NOT NULL DEFAULT '',
						part_mtime_ns      INTEGER NOT NULL DEFAULT 0,
						done_chunks_blob   BLOB,
						staged_pack_id     TEXT,
						refs_blob          BLOB,
						error              TEXT NOT NULL DEFAULT '',
						updated_at         INTEGER NOT NULL,
						UNIQUE(direction, logical_path)
					)`,
					`INSERT OR IGNORE INTO transfer_queue_v3(
						id, direction, local_path, logical_path, state, size, mtime_ns,
						content_hash, done_chunks_blob, staged_pack_id, refs_blob, error, updated_at
					) SELECT id, 'upload', local_path, logical_path, state, size, mtime_ns,
						content_hash, done_chunks_blob, staged_pack_id, refs_blob, error, updated_at
					FROM transfer_queue`,
					`DROP TABLE transfer_queue`,
					`ALTER TABLE transfer_queue_v3 RENAME TO transfer_queue`,
				}
				for _, q := range mig {
					if _, err := tx.Exec(q); err != nil {
						_ = tx.Rollback()
						_ = db.Close()
						return nil, err
					}
				}
			}
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, CurrentSchemaVersion)); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			_ = db.Close()
			return nil, err
		}
	}

	return &Index{db: db, path: dbPath}, nil
}

// Close closes the underlying SQLite connection.
func (idx *Index) Close() error {
	if idx == nil || idx.db == nil {
		return nil
	}
	return idx.db.Close()
}

// GetState reads a key from meta_state. Returns ("", false, nil) if missing.
func (idx *Index) GetState(key string) (string, bool, error) {
	var val string
	err := idx.db.QueryRow(`SELECT value FROM meta_state WHERE key = ?`, key).Scan(&val)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// SetState upserts a key/value in meta_state.
func (idx *Index) SetState(key, value string) error {
	_, err := idx.db.Exec(
		`INSERT INTO meta_state(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		key, value,
	)
	return err
}

// GetLocalHLC returns the persisted local HLC (zero if unset).
func (idx *Index) GetLocalHLC() (HLC, error) {
	v, ok, err := idx.GetState("local_hlc")
	if err != nil || !ok || v == "" {
		return HLC{}, err
	}
	return ParseHLCHex(v)
}

// GetPurgeFloorHLC returns the highest observed PurgeFloorHLC across snapshots.
func (idx *Index) GetPurgeFloorHLC() (HLC, error) {
	v, ok, err := idx.GetState("purge_floor_hlc")
	if err != nil || !ok || v == "" {
		return HLC{}, err
	}
	return ParseHLCHex(v)
}

// GetLastSeq returns the last allocated sequence number for this device.
func (idx *Index) GetLastSeq() (uint64, error) {
	v, ok, err := idx.GetState("last_seq")
	if err != nil || !ok || v == "" {
		return 0, err
	}
	var seq uint64
	if _, err := fmt.Sscanf(v, "%d", &seq); err != nil {
		return 0, err
	}
	return seq, nil
}

// HasAppliedEvent reports whether assetName or (deviceID, seq) has already been applied.
func (idx *Index) HasAppliedEvent(deviceID string, seq uint64) (bool, error) {
	var one int
	err := idx.db.QueryRow(`SELECT 1 FROM applied_events WHERE device_id = ? AND seq = ?`, deviceID, seq).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// BuildSeqSet reconstructs the compact IncludedSeq vector from applied_events.
func (idx *Index) BuildSeqSet() (SeqSet, error) {
	rows, err := idx.db.Query(`SELECT device_id, seq FROM applied_events ORDER BY device_id, seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ss := make(SeqSet)
	for rows.Next() {
		var dev string
		var seq uint64
		if err := rows.Scan(&dev, &seq); err != nil {
			return nil, err
		}
		ss.Insert(dev, seq)
	}
	return ss, rows.Err()
}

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
		assetName, releaseTag, ev.DeviceID, ev.Seq, hp, time.Now().Unix(),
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

	// Mark IncludedSeq ranges in applied_events using synthetic snapshot markers
	// only where not already recorded so future event replay skips included events.
	now := time.Now().Unix()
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
		// If the row was never seen yet (e.g. out-of-order replay), insert a stub
		// so the state transition is not lost.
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

// ProtectedBlobIDs returns the union of blob IDs referenced by live entries
// (entry_blob_refs) and in-flight transfer_queue rows (both refs_blob and
// done_chunks_blob). Callers must also guard against non-empty outbox_events.
func (idx *Index) ProtectedBlobIDs() (map[[32]byte]struct{}, error) {
	out := make(map[[32]byte]struct{})

	rows, err := idx.db.Query(`SELECT DISTINCT blob_id FROM entry_blob_refs`)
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

	trows, err := idx.db.Query(`SELECT refs_blob, done_chunks_blob FROM transfer_queue WHERE state != 'committed'`)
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
				for _, r := range refs {
					out[r.BlobID] = struct{}{}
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

// GetTransferItem fetches a transfer_queue row by (direction, logicalPath).
func (idx *Index) GetTransferItem(direction, logicalPath string) (TransferItem, bool, error) {
	row := idx.db.QueryRow(`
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

// UpsertTransferItem inserts or replaces a transfer_queue row.
func (idx *Index) UpsertTransferItem(it TransferItem) error {
	var hashParam any
	if it.HasHash {
		h := make([]byte, 32)
		copy(h, it.ContentHash[:])
		hashParam = h
	}
	updatedAt := it.UpdatedAt
	if updatedAt == 0 {
		updatedAt = time.Now().Unix()
	}
	dir := it.Direction
	if dir == "" {
		dir = "upload"
	}
	_, err := idx.db.Exec(`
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

// DeleteTransferItem removes a transfer_queue row by (direction, logicalPath).
func (idx *Index) DeleteTransferItem(direction, logicalPath string) error {
	_, err := idx.db.Exec(`DELETE FROM transfer_queue WHERE direction = ? AND logical_path = ?`, direction, logicalPath)
	return err
}

// LookupLiveBlobLocation returns one BlobGCLive location for blobID, if any.
func (idx *Index) LookupLiveBlobLocation(blobID [32]byte) (BlobRecord, bool, error) {
	rows, err := idx.db.Query(`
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
func (idx *Index) LookupLiveEntryByHash(hash [32]byte) (FileEntry, bool, error) {
	rows, err := idx.db.Query(`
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
		for _, r := range e.Refs {
			_, ok, lerr := idx.LookupLiveBlobLocation(r.BlobID)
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

// AddTransferQueueBlobs is a small test/S7 helper inserting an upload transfer_queue row.
func (idx *Index) AddTransferQueueBlobs(localPath, logicalPath, state string, refsBlob, doneChunksBlob []byte) error {
	_, err := idx.db.Exec(`
		INSERT INTO transfer_queue(direction, local_path, logical_path, state, size, mtime_ns, refs_blob, done_chunks_blob, updated_at)
		VALUES('upload', ?, ?, ?, 0, 0, ?, ?, ?)
		ON CONFLICT(direction, logical_path) DO UPDATE SET state=excluded.state, refs_blob=excluded.refs_blob, done_chunks_blob=excluded.done_chunks_blob, updated_at=excluded.updated_at
	`, localPath, logicalPath, state, refsBlob, doneChunksBlob, time.Now().Unix())
	return err
}

// extractCheckpointBlobIDs reads blob_id[32] entries from a GHC1 ChunkCheckpoint
// without importing internal/engine (keeps dependency DAG acyclic).
// Header: "GHC1"(4) + ver(1) + flags(1) + reserved(2) + hash(32) + totalSize(8) + chunkSize(8) + count(4) = 60 bytes.
// Entry: index(4) + blobID(32) + offset(8) + plainLen(8) + encLen(8) + state(1) + tagLen(2) + tag(tagLen) + uploadedAt(8).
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

// ListDeviceLastHLC returns the highest observed HLC per device in applied_events.
func (idx *Index) ListDeviceLastHLC() (map[string]HLC, error) {
	rows, err := idx.db.Query(`SELECT device_id, MAX(hlc_packed) FROM applied_events GROUP BY device_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]HLC)
	for rows.Next() {
		var dev string
		var hp int64
		if err := rows.Scan(&dev, &hp); err != nil {
			return nil, err
		}
		h, _ := UnpackHLC(uint64(hp))
		out[dev] = h
	}
	return out, rows.Err()
}

// QuarantineEvent persists a skipped event in quarantined_events.
func (idx *Index) QuarantineEvent(q QuarantinedEvent) error {
	hp, err := q.HLC.PackInt64()
	if err != nil {
		return err
	}
	_, err = idx.db.Exec(`
		INSERT INTO quarantined_events(asset_name, release_tag, device_id, seq, hlc_packed, reason, detail, detected_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(asset_name) DO UPDATE SET reason=excluded.reason, detail=excluded.detail, detected_at=excluded.detected_at
	`, q.AssetName, q.ReleaseTag, q.DeviceID, q.Seq, hp, q.Reason, q.Detail, q.DetectedAt)
	return err
}

// ListQuarantined returns all quarantined events ordered by detection time.
func (idx *Index) ListQuarantined() ([]QuarantinedEvent, error) {
	rows, err := idx.db.Query(`SELECT asset_name, release_tag, device_id, seq, hlc_packed, reason, detail, detected_at FROM quarantined_events ORDER BY detected_at`)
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

// GetEntry returns the entry at logical path (including tombstones if present).
func (idx *Index) GetEntry(logicalPath string) (FileEntry, bool, error) {
	row := idx.db.QueryRow(`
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

// ListDir returns live direct children under parentPath ("" for root) using
// exact parent_path equality (no LIKE wildcard or ASCII case bugs).
func (idx *Index) ListDir(parentPath string) ([]FileEntry, error) {
	rows, err := idx.db.Query(`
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

// ListAllEntries returns all entries (optionally including tombstones) ordered by path.
func (idx *Index) ListAllEntries(includeTombstones bool) ([]FileEntry, error) {
	q := `SELECT path, kind, size, mode, mtime_ns, content_hash, chunk_algo, refs_blob, hlc_packed, device_id FROM entries`
	if !includeTombstones {
		q += ` WHERE kind != 2`
	}
	q += ` ORDER BY path`
	rows, err := idx.db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEntries(rows)
}

// ListLiveChildren returns live descendants strictly under dirPath+"/" without LIKE.
func (idx *Index) ListLiveChildren(dirPath string) ([]FileEntry, error) {
	prefix := dirPath + "/"
	hi := prefix[:len(prefix)-1] + string(byte('/')+1)
	rows, err := idx.db.Query(`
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

// GetBlobLocations returns all known release tags holding blobID.
func (idx *Index) GetBlobLocations(blobID [32]byte) ([]BlobRecord, error) {
	rows, err := idx.db.Query(`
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
func (idx *Index) ListAllBlobs() ([]BlobRecord, error) {
	rows, err := idx.db.Query(`
		SELECT blob_id, release_tag, enc_size, plain_size, kind, hlc_packed, device_id, gc_state, gc_marked_hlc, gc_hlc, gc_device_id
		FROM blob_locations ORDER BY blob_id, release_tag
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBlobs(rows)
}

// ValidateTreeConflicts checks all live entries for file-vs-descendant collisions.
func (idx *Index) ValidateTreeConflicts() ([]TreeConflict, error) {
	live, err := idx.ListAllEntries(false)
	if err != nil {
		return nil, err
	}
	return DetectTreeConflicts(live), nil
}

// IsBlobReferenced returns true if at least one live entry references blobID.
func (idx *Index) IsBlobReferenced(blobID [32]byte) (bool, error) {
	var one int
	err := idx.db.QueryRow(`SELECT 1 FROM entry_blob_refs WHERE blob_id = ? LIMIT 1`, blobID[:]).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// IsVolumeSealed reports whether a meta-<devID>-NNNNN release tag is sealed locally.
func (idx *Index) IsVolumeSealed(releaseTag string) (bool, error) {
	var one int
	err := idx.db.QueryRow(`SELECT 1 FROM sealed_volumes WHERE release_tag = ?`, releaseTag).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// MarkVolumeSealed marks a rolled event volume sealed once fully applied.
func (idx *Index) MarkVolumeSealed(releaseTag, devID string, maxSeq uint64) error {
	_, err := idx.db.Exec(`
		INSERT INTO sealed_volumes(release_tag, device_id, max_seq, sealed_at)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(release_tag) DO UPDATE SET max_seq=MAX(sealed_volumes.max_seq, excluded.max_seq)
	`, releaseTag, devID, maxSeq, time.Now().Unix())
	return err
}

// ListOutbox returns all pending/uploaded outbox records ordered by seq.
func (idx *Index) ListOutbox() ([]OutboxRecord, error) {
	rows, err := idx.db.Query(`
		SELECT seq, asset_name, release_tag, hlc_packed, enc_path, enc_size, state, created_at, last_error
		FROM outbox_events ORDER BY seq
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxRecord
	for rows.Next() {
		var r OutboxRecord
		var hp int64
		if err := rows.Scan(&r.Seq, &r.AssetName, &r.ReleaseTag, &hp, &r.EncPath, &r.EncSize, &r.State, &r.CreatedAt, &r.LastError); err != nil {
			return nil, err
		}
		r.HLC, _ = UnpackHLC(uint64(hp))
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteOutbox removes a committed outbox row.
func (idx *Index) DeleteOutbox(seq uint64) error {
	_, err := idx.db.Exec(`DELETE FROM outbox_events WHERE seq = ?`, seq)
	return err
}

// HasPendingOutbox reports whether any outbox rows remain.
func (idx *Index) HasPendingOutbox() (bool, error) {
	var one int
	err := idx.db.QueryRow(`SELECT 1 FROM outbox_events LIMIT 1`).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// UpdateOutboxError records the latest upload failure message for an outbox entry.
func (idx *Index) UpdateOutboxError(seq uint64, msg string) error {
	_, err := idx.db.Exec(`UPDATE outbox_events SET last_error = ? WHERE seq = ?`, msg, seq)
	return err
}

// RecordOutboxEvent atomically inserts an outbox row and bumps meta_state last_seq & local_hlc.
func (idx *Index) RecordOutboxEvent(r OutboxRecord) error {
	hp, err := r.HLC.PackInt64()
	if err != nil {
		return err
	}
	hx, err := r.HLC.Hex()
	if err != nil {
		return err
	}
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`
		INSERT INTO outbox_events(seq, asset_name, release_tag, hlc_packed, enc_path, enc_size, state, created_at, last_error)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, '')
	`, r.Seq, r.AssetName, r.ReleaseTag, hp, r.EncPath, r.EncSize, r.State, r.CreatedAt); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		INSERT INTO meta_state(key, value) VALUES('last_seq', ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value
	`, fmt.Sprintf("%d", r.Seq)); err != nil {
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

// FindBySubstring returns live entries whose logical path contains substr (case-sensitive).
func (idx *Index) FindBySubstring(substr string) ([]FileEntry, error) {
	all, err := idx.ListAllEntries(false)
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
