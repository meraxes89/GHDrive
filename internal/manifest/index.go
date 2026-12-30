package manifest

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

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

// Index is the pure-Go modernc.org/sqlite local manifest cache.
// It owns SQLite lifecycle, transactions, KV state, and exposes narrow
// domain repositories via Entries(), Outbox(), Transfers(), and Quarantine().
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
		if err := migrateIndexSchema(db, userVer); err != nil {
			_ = db.Close()
			return nil, err
		}
	}

	return &Index{db: db, path: dbPath}, nil
}

func migrateIndexSchema(db *sql.DB, userVer int) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if userVer == 0 {
		if _, err := tx.Exec(schemaDDL); err != nil {
			return err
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
					return err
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
					return err
				}
			}
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, CurrentSchemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// Close closes the underlying SQLite connection.
func (idx *Index) Close() error {
	if idx == nil || idx.db == nil {
		return nil
	}
	return idx.db.Close()
}

// Entries returns the narrow repository for file entries and blob locations.
func (idx *Index) Entries() *EntryRepo { return &EntryRepo{db: idx.db} }

// Outbox returns the narrow repository for durable local outbox events.
func (idx *Index) Outbox() *OutboxRepo { return &OutboxRepo{db: idx.db} }

// Transfers returns the narrow repository for resumable transfer_queue rows.
func (idx *Index) Transfers() *TransferRepo { return &TransferRepo{db: idx.db} }

// Quarantine returns the narrow repository for quarantined events.
func (idx *Index) Quarantine() *QuarantineRepo { return &QuarantineRepo{db: idx.db} }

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

// HasAppliedEvent reports whether (deviceID, seq) has already been applied.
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
	`, releaseTag, devID, maxSeq, nowUnix())
	return err
}
