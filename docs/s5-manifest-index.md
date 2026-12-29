# S5 Architecture: Manifest, HLC & Local Index (`internal/manifest`)

> **Status:** Locked v2 (Implemented & Verified)  
> **Depends on:** Go stdlib + **S1** (`internal/config`) + **S2** (`internal/crypto`) + **S3** (`internal/storage`) + **S4** (`internal/pack`) + `modernc.org/sqlite` (pure Go, `CGO_ENABLED=0`)  
> **Consumed by:** **S6** (Volume Manager & GC), **S7** (Transfer & Batch Engine), **S8** (CLI Surface)

---

## 0. Hardening Summary (v1 → Locked v2)

1. **`SeqSet` Interval Vectors & Multi-Snapshot Bootstrap:** Replaces scalar `highWaterHLC` with compact per-device `SeqRange` intervals so late-arriving offline events are never skipped. `SelectNonDominatedSnapshots` merges all non-dominated snapshots (`snap_<hlc>_<devID>_<seq>.enc` in `meta-snap-NNNNN`).
2. **`meta-vault` Bootstrap & Anti-Downgrade:** `InitVault`/`OpenVault` store `vault.json` + `keycheck.enc` (encrypted under S2 `MetaKey`, binding `SHA-256(raw vault.json)`). KDF bounds are validated via `crypto.KDFParams.Validate()` **before** running Argon2id.
3. **Atomic Bundled `BlobRecord` + Multi-Location `blob_locations`:** `OpPut`/`OpMove` embed `InlineBlobs[]` atomically; `blob_locations(blob_id, release_tag)` preserves concurrent duplicate uploads across devices.
4. **Indefinite Tombstones + `PurgeFloorHLC`:** Default compaction keeps tombstones indefinitely; explicit non-zero `purgeFloor` quarantines un-applied pre-floor events as `before_purge_floor`.
5. **Signed-SQLite-Safe HLC & `MaxClockDrift = 24h` Quarantine:** `MaxHLCWallMS = (1 << 47) - 1` keeps bit 63 clear so packed HLCs sort identically in Go (`uint64`) and SQLite (`int64`). Events `> now + 24h` are quarantined without advancing healthy `local_hlc`.
6. **File-vs-Dir Tree Conflict Detection:** `DetectTreeConflicts` / `ValidateTreeConflicts` catch POSIX hierarchy collisions (`docs/notes` vs `docs/notes/todo.md`).
7. **Advisory `manifest.lock` + Durable Outbox:** Build-tagged `syscall.Flock` (Android/Termux compatible) serializes writers; encrypted events persist to `RepoStateDir/outbox/` + `outbox_events` **before** upload.
8. **Per-Device `meta-<devID>-NNNNN` + Pure-Go SQLite Schema:** DSN URI PRAGMAs (`WAL`, `busy_timeout=5000`, `foreign_keys=1`), `PRAGMA user_version = 1`, partial index `idx_entries_parent_live`, binary `1 + 48*N` `refs_blob`, transactional `entry_blob_refs` reverse index.
9. **Streaming `GHM1` Binary TLV Codec:** Stdlib-only with optional `gzip` (`>= 1 KiB`) and strict `io.LimitReader` decompression caps (`16 MiB` events, `512 MiB` snapshots).

---

## 1. Module Layout

```text
internal/manifest/
├── errors.go           # Sentinel errors
├── hlc.go              # Signed-SQLite-safe HLC (47b WallMS | 16b Logical), Tick, Observe, Compare
├── seqset.go           # Compact SeqRange interval set (Insert, Contains, Merge, Dominates)
├── types.go            # VaultHeader, FileEntry, BlobRecord, Event, SnapHeader, path & ref validation
├── codec.go            # Streaming GHM1 TLV + bounded gzip + S2 MetaKey encrypt/decrypt
├── merge.go            # ShouldWin, SelectNonDominatedSnapshots, DetectTreeConflicts
├── lock_unix.go        # Advisory syscall.Flock (Unix/Android/Termux)
├── lock_windows.go     # Windows stub
├── index.go            # Pure-Go modernc.org/sqlite cache, queries, outbox, reverse index
├── vault.go            # InitVault / OpenVault
├── sync.go             # Sync, CommitBatch, Compact
├── manifest_test.go    # Unit tests (HLC, SeqSet, codec, vault, special chars, E2E sync/compact)
└── regression_test.go  # P0/P1 adversarial oracles (offline evt, snapshots, 2036 clock, dup blobs, purge floor, conflicts, KDF downgrade)
```
