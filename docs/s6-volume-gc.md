# S6 Architecture: Volume Manager & GC (`internal/volume`)

> **Status:** Locked v2 (Implemented & Verified)  
> **Depends on:** Go stdlib + **S1** (`internal/config`) + **S2** (`internal/crypto`) + **S3** (`internal/storage`) + **S4** (`internal/pack`) + **S5** (`internal/manifest`)  
> **Consumed by:** **S7** (Transfer & Batch Engine), **S8** (CLI Surface: `gc`, `fsck`, `status`, `doctor`)

---

## 0. Hardening Summary (v1 → Locked v2)

1. **Two-Phase `retire → sweep` via S5 `OpBlobState` (`0x14`):** Committed unreferenced blobs move `live → retiring` first (`gc_marked_hlc`); physical deletion occurs only once `now - gc_marked_hlc >= BlobRetireGrace` (default `7d`). Re-referenced retiring blobs emit `ActionCancelRetire` (`live`).
2. **S5 Additive Seam & Lock-Safe Execution:** Added `OpBlobState = 0x14`, `blob_locations` `gc_*` columns (SQLite `user_version` `1 -> 2` migration), `ProtectedBlobIDs()` (covering `entry_blob_refs` + `transfer_queue.refs_blob` + `transfer_queue.done_chunks_blob`), and `SyncWithLockHeld` / `CommitBatchWithLockHeld` so GC holds `manifest.lock` continuously with zero deadlock.
3. **Verified-Snapshot Coverage & Active-Volume Protection:** `meta-*` events/snapshots are deletable only when covered by verified surviving snapshots (`>= MinKeepSnapshots=2`, dominating `IncludedSeq` and `PurgeFloorHLC`). GC never deletes `meta-vault`, unknown asset names, or the highest-numbered `vol-<dev>-*` / `meta-<dev>-*` for **any** device.
4. **Lock-Free-I/O `Allocator`:** Immutable `Slot{VolumeTag, release}` (`sync.Once`), `uncertain` slot tracking on ambiguous drops, and `store.List` reconciliation outside `Allocator.mu` on `MarkVolumeFull`.
5. **Read-Only `fsck` & Explicit `RepairMissingLocations`:** Splits `missing_blob` (critical) from `degraded_replica` (warning), flags `unknown_asset`, verifies S2 decrypt + keyed `BLAKE3` + `GHPK` footer in deep mode, and isolates verified recovery into `RepairMissingLocations`.
6. **Accurate `StatusReport`:** Separates `LogicalBytes`, `UniquePlainBytes`, `LiveEncBytes`, `DuplicateReplicaEncBytes`, `RetiringEncBytes`, `OrphanEncBytes`, `DeadPackSlicePlainBytes`, and `MetaEncBytes`.

---

## 1. Module Layout

```text
internal/volume/
├── errors.go           # Sentinel errors
├── naming.go           # Format/ParseVolumeTag (hyphenated devIDs), Format/ParseDataAssetName
├── allocator.go        # Thread-safe per-device vol-<devID>-NNNNN slot allocator
├── gc.go               # RunGC (two-phase retire/sweep, cancel_retire, dup prune, orphans, meta-*, empty vols)
├── fsck.go             # Read-only fast + deep S2/S4 integrity auditor
├── repair.go           # Explicit verified RepairMissingLocations
├── status.go           # Exact byte/volume StatusReport
├── volume_test.go      # Naming, concurrent Allocator rollover, fast/deep fsck, status
└── regression_test.go  # Two-phase grace, cancel-retire, done_chunks protection, quarantine block, remote active volume
```
