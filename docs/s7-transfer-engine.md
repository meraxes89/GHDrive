# GHDrive S7 Architecture Spec — Transfer & Batch Engine (`internal/engine`)

> **Status:** Locked v2 (Implemented & Verified)
> **Package:** `internal/engine`
> **Dependencies:** S1 (`internal/config`), S2 (`internal/crypto`), S3 (`internal/storage`), S4 (`internal/pack`), S5 (`internal/manifest` v3 seam), S6 (`internal/volume`), stdlib only. Zero new external dependencies.

> **Implementation Notes:**
> - S5 schema migrated **`2 → 3`** (`transfer_queue.direction`, `UNIQUE(direction, logical_path)`, `chunk_size`, `part_path`, `part_mtime_ns`, and `idx_entries_hash`).
> - `Sync` split into `SyncPull` → outbox GC guard → `FlushOutbox` (closes the S6 Contract #3 inversion).
> - `GHC1` `ChunkCheckpoint` carries full `{index, blob_id, offset, plain_len, enc_len, state, release_tag, uploaded_at}` and is parsed directly by S5 `ProtectedBlobIDs()`.
> - `Pull` uses Go's `os.Root` containment walk, case-collision check, S5 tree-conflict gate, frame-aligned `CoalesceRatio` (`0.45`), `RangeMergeGap = 4 MiB`, `GetRange` retry/fallback, and replica failover.
> - Verification on Termux `android/arm64` runs with `CGO_ENABLED=0 go test -count=1 ./...`, `go vet ./...`, and `CGO_ENABLED=0 go build -o bin/ghdrive ./cmd/ghdrive`.

---

## 1. Purpose, Scope & Non-Goals

S7 is the orchestration brain of GHDrive. It connects S1–S6 into crash-safe, resumable, bounded-memory, multi-worker pipelines for moving files between a local disk and the encrypted remote store.

### In Scope
- **`Push`**: local directory or single file → remote (scan, ignore, filter, diff, classify, pack/chunk, dedup, encrypt, allocate, upload, batched manifest commit).
- **`Pull`**: remote path/prefix → local directory (sync optional, filter, smart read-coalescing download planner, `.ghdrive-part` offset resume, keyed-`BLAKE3` verification, atomic rename).
- **`StreamFile`** (`cat` seam for S8): stream a single logical file directly to an `io.Writer` with verification and frame-range reads where applicable.
- **`DryRun`**: produce an exact, side-effect-free transfer plan (byte counts, blob counts, skipped/deleted/coalesced stats).
- **Resumable transfer state**: durable progress tracking via S5's `transfer_queue` table so interrupted uploads/downloads pick up where they left off.
- **Progress & structured events**: throttled, machine-readable event callback suitable for both terminal progress bars and `--json` NDJSON in S8.
- **Termux/mobile-safe resource bounds**: capped worker counts, capped RAM buffers, and `0600` temp-file spillover for large encrypted blobs.

### Non-Goals
- CLI flags, Cobra wiring, human formatting, or interactive prompts (S8).
- Garbage collection, `fsck`, or replica repair (already implemented in S6).
- `FastCDC` variable chunking, FUSE/WebDAV serving, or TUI browsing (Phase 2 / S9).
- Distributed locking across devices (multi-device safety comes from S5 HLC + S6 per-device volumes).

---

## 2. Package Layout

```text
internal/engine/
  errors.go           # Typed sentinel errors & structured TransferError wrapper
  types.go            # Options, Plan, Result, ProgressEvent, Mode constants
  filter.go           # Glob include/exclude matcher (layered on S1 .ghdriveignore)
  scanner.go          # Local filesystem walker, path normalization, diff classifier
  tempbuf.go          # Bounded RAM -> 0600 disk spillover ReadSeeker for S3 Put
  uploader.go         # Pack/standalone/chunked lanes, dedup, encrypt, S6 reserve + S3 Put
  committer.go        # Batched S5 CommitBatch with count/time checkpoints & outbox safety
  planner.go          # Smart read-coalescing download planner (full vs range vs chunked)
  downloader.go       # Scatter-write, range-coalesce, parallel chunked .ghdrive-part resume
  transfer_state.go   # Compact encoding of transfer_queue resume state (done chunks, staged pack)
  engine.go           # Public Engine struct: Push, Pull, StreamFile, Cancel
  engine_test.go      # End-to-end unit tests on LocalFSStore
  regression_test.go  # Crash/resume, GC-race, partial failure, coalescing, path-traversal tests
```

---

## 3. Existing S1–S6 Contracts & Required Small Seams

### Contracts S7 MUST Enforce
1. **S6 Writer Contract #1 (GC-Safe Dedup):** Never deduplicate a new upload against a `blob_locations` row whose `GCState != manifest.BlobGCLive`.
2. **S6 Writer Contract #2 (Resume Head-Check):** Before committing a resumed chunk/blob previously marked `'uploaded'` in `transfer_queue`, confirm it still exists via `store.Head(ctx, releaseTag, assetName)`. If `storage.ErrNotFound`, clear the chunk's uploaded status and re-upload it.
3. **S6 Writer Contract #3 (Offline Outbox Guard):** On reconnect after offline work, refuse to push an `outbox_events` entry referencing a blob that remote state now marks `BlobGCDeleted` (surface error / re-upload from local file if still present).
4. **S5 Lock Hazard:** Never call `manifest.Manager.Sync` or `CommitBatch` while holding `manifest.lock` (use `*WithLockHeld` variants if composing locked operations).
5. **S3 `Put` Contract:** `storage.BlobStore.Put` requires an `io.ReadSeeker` with exact pre-known `PutOptions.Size` (`0 < Size <= 2 GiB`). Encrypted size must be computed/staged before calling `Put`.
6. **S2 Frame Contract:** Data blobs use `crypto.PurposeData`, `4 MiB` AEAD frames, and `BlobID` as `contextID`. `crypto.FrameRangeFor` / `pack.FrameRangeForRef` map plaintext byte ranges to exact encrypted frame spans.
7. **S4 Ownership Contract:** `*pack.PackResult` and `*pack.StagedChunk` own temp files; callers must `Close()` on every path (including errors/cancels).

### Minimal S5 Seam Additions Needed by S7
`internal/manifest/index.go` already defines the `transfer_queue` table and `AddTransferQueueBlobs`, but S7 needs a few small CRUD helpers on `*manifest.Index`:
- `GetTransferItem(logicalPath string) (TransferItem, bool, error)`
- `UpsertTransferItem(item TransferItem) error`
- `ListTransferItems(state string) ([]TransferItem, error)`
- `DeleteTransferItem(logicalPath string) error`
- `ClearCompletedTransfers() error`
- Optional: `LookupLiveBlobLocation(blobID [32]byte) (BlobRecord, bool, error)` (returns only `gc_state = 0` rows so S6 contract #1 is impossible to bypass accidentally).

---

## 4. Public API & Defaults

```go
type Engine struct {
    Config   *config.Config
    Keyring  *crypto.Keyring
    Store    storage.BlobStore
    Manifest *manifest.Manager
    Alloc    *volume.Allocator
    PackOpts pack.Options
}

type PushOptions struct {
    LocalRoot       string
    RemotePrefix    string        // "" for vault root, or validated POSIX prefix
    DryRun          bool
    SyncFirst       bool          // Run Manifest.Sync before diffing (default: true)
    ChecksumDiff    bool          // Hash local files instead of (size, mtime_ns) fast-path
    DeleteRemote    bool          // Emit OpDelete for remote entries absent locally under RemotePrefix
    Include         []string
    Exclude         []string
    UploadWorkers   int           // Default: 4 (clamped [1, 16])
    PackWorkers     int           // Default: 1 (max concurrent open packers)
    EncryptWorkers  int           // Default: runtime.GOMAXPROCS(0) clamped [1, 4]
    CommitEveryBlob int           // Default: 100
    CommitEveryTime time.Duration // Default: 60s
    MaxRAMBuffer    int64         // Default: 8 MiB per encrypted staging buffer (spillover above)
    OnProgress      func(ProgressEvent)
}

type PullOptions struct {
    RemotePrefix       string
    LocalRoot          string
    DryRun             bool
    SyncFirst          bool          // Default: true
    ChecksumVerify     bool          // Verify already-existing local files by hash (default: false)
    Overwrite          bool          // Replace differing local files (default: true; false = skip conflicts)
    Include            []string
    Exclude            []string
    DownloadWorkers    int           // Default: 4 (clamped [1, 16])
    CoalesceRatio      float64       // Default: 0.45 (45% of blob bytes requested -> whole-blob fetch)
    CoalesceMinEntries int           // Default: 4 (4+ files from same pack -> whole-blob fetch)
    RangeMergeGap      int64         // Default: 512 KiB (merge nearby frame ranges into 1 HTTP Range)
    MaxConcurrentPacks int           // Default: 2 (bounds peak disk/RAM for scatter-writes)
    OnProgress         func(ProgressEvent)
}

type TransferResult struct {
    DryRun         bool
    FilesScanned   int
    FilesPlanned   int
    FilesSkipped   int
    FilesDone      int
    FilesDeleted   int
    FilesFailed    int
    BlobsUploaded  int
    BlobsDeduped   int
    BlobsDownloaded int
    RangeRequests  int
    BytesLogical   int64
    BytesWire      int64
    BytesSavedDedup int64
    EventsCommitted int
    Duration       time.Duration
    Errors         []TransferError
}
```

> **Note on Termux / ARM64 memory budget:** With `UploadWorkers = 4` and `MaxRAMBuffer = 8 MiB`, peak staging RAM is ~32 MiB before spilling to `0600` temp files in `CacheDir/tmp`.

---

## 5. Upload Pipeline (`Push`)

```mermaid
flowchart LR
    S["1. Scanner (.ghdriveignore + filters)"] --> D["2. Diff vs S5 Index"]
    D -->|"empty (0B)"| C["7. Batched Committer"]
    D -->|"pack (<16 MiB)"| P["3a. Packer Lane (64 MiB)"]
    D -->|"standalone (16-64 MiB)"| ST["3b. Standalone Lane"]
    D -->|"chunked (>=64 MiB)"| CH["3c. Chunked Lane"]
    P --> E["4. Dedup (live only) + S2 Encrypt"]
    ST --> E
    CH --> E
    E --> U["5. S6 Allocator + S3 Put Worker Pool"]
    U --> C
```

### Stage 1: Scan & Filter
- Walks `LocalRoot` using `filepath.WalkDir` (does **not** follow symlinks by default; skips sockets, FIFOs, and device nodes with a warning).
- Applies S1's `.ghdriveignore` first, then `Include` / `Exclude` globs.
- Normalizes relative paths to canonical POSIX (`manifest.ValidateLogicalPath`); skips invalid names (recording a non-fatal `TransferError` rather than aborting the whole batch).
- Records `{LocalPath, LogicalPath, Size, Mode, ModTimeNS}`.
- Handles single-file `LocalRoot` cleanly (uploads as `RemotePrefix` or basename).

### Stage 2: Diff & Placement Classification
- If `SyncFirst` is true, runs `Manifest.Sync(ctx)` before reading `Index`.
- For each scanned file:
  - Looks up `Index.GetEntry(logicalPath)`.
  - If remote entry exists and `Kind == KindFile`:
    - Fast path (`!ChecksumDiff`): skip if `Size == entry.Size && ModTimeNS == entry.ModTimeNS`.
    - Checksum path (`ChecksumDiff`): compute keyed `BLAKE3-256`; skip if equal to `entry.ContentHash`.
  - Otherwise classifies via `pack.ClassifySize(size, PackOpts)`:
    - `ModeEmpty` (`0 B`): queue `OpPut` with `Refs: nil` and keyed empty `ContentHash` directly to Committer.
    - `ModePack` (`< 16 MiB`): send to Packer Lane.
    - `ModeStandalone` (`16–64 MiB`): send to Standalone Lane.
    - `ModeChunked` (`>= 64 MiB`): send to Chunked Lane.
- If `DeleteRemote` is true, emits `OpDelete` for live remote files under `RemotePrefix` that were not seen locally (and match active `Include`/`Exclude` filters).

### Stage 3: Packing, Chunking & Encrypt-to-Spillover
- **Packer Lane:** Feeds files into an active `*pack.Packer`. Whenever adding a file would exceed `PackOpts.MaxPackSize` (64 MiB) or the input channel closes, calls `Flush()` → hands `*pack.PackResult` to the Encrypt/Upload stage along with the slice of pending file entries pointing into that pack.
  - Files inside a pack are **only committed** after the pack blob is uploaded and confirmed (`OutcomeCommitted` or `OutcomeAlreadyExists` + `Head` verified).
  - *Question for DC:* Should a single failed file inside a pack abort that pack, or should we rollback/skip just that file? (S4 `Packer` only rolls back intra-pack dedup automatically; once a file's bytes are read and fail mid-stream, skipping that file requires rollback support or pre-staging.)
- **Standalone / Chunked Lane:** Calls `pack.NewChunker(...).PlanSeekable(f, size)` for regular files (or `SplitStream` for non-seekable streams).
  - For chunked files, checks `transfer_queue` for a matching `(local_path, logical_path, size, mtime_ns)`. Any chunk already marked `uploaded` is verified with `store.Head` (S6 contract #2) before skipping re-upload.
  - Each chunk/standalone is encrypted via S2 `crypto.NewEncryptWriter` (`PurposeData`, `contextID = blobID`) into a `tempbuf` (`<= 8 MiB` in RAM, spills to `0600` temp file in `CacheDir/tmp`).
- **Live-Only Dedup (S6 Contract #1):**
  - Before encrypting/uploading any blob (`pack`, `standalone`, or `chunk`), query `Index.LookupLiveBlobLocation(blobID)` (`gc_state == BlobGCLive`).
  - If found, skip S2 encrypt + S3 `Put`, increment `BlobsDeduped` and `BytesSavedDedup`, and reference the existing `blobID` directly in the file's `OpPut`.
  - Never dedup against `BlobGCRetiring` or `BlobGCDeleted`.

### Stage 4: Upload & Volume Allocation
- Reserve a slot from S6 `Alloc.Reserve(ctx)`.
- Upload `tempbuf` via `store.Put(ctx, slot.VolumeTag, assetName, rs, PutOptions{Size: encSize})`.
  - Asset name uses `volume.FormatDataAssetName(blobID)` (`c_<64hex>.enc`).
- Release slot with exact outcome:
  - `nil` error → `OutcomeCommitted`
  - `storage.ErrAlreadyExists` → `OutcomeAlreadyExists` (treat as success; record location in `InlineBlobs`)
  - `storage.ErrVolumeFull` / HTTP 422 asset-limit → `OutcomeFailed`, call `Alloc.MarkVolumeFull(slot.VolumeTag)`, retry on next slot (bounded retries)
  - Timeout / ambiguous transport error → `OutcomeAmbiguous` (stays uncertain until reconciled)
  - Definitive 4xx / canceled → `OutcomeFailed`
- Always `Close()` `tempbuf` and `*pack.PackResult` / `*pack.StagedChunk` immediately after `Put` finishes to reclaim disk space.

### Stage 5: Batched Committer
- Accumulates ready `CommitUnit`s:
  - Completed `ModeEmpty` entries
  - Completed `ModePack` blobs (1 `InlineBlob` + N `OpPut`s atomically in the same event)
  - Completed `ModeStandalone` blobs (1 `InlineBlob` + 1 `OpPut`)
  - Completed `ModeChunked` files (all chunk `InlineBlob`s + 1 `OpPut`)
- Flushes via `Manifest.CommitBatch(ctx, ops)` whenever ANY of:
  - `pendingBlobs >= CommitEveryBlob` (default 100)
  - `time.Since(lastCommit) >= CommitEveryTime` (default 60s)
  - Input stream ends (final flush)
- On checkpoint commit failure (e.g., network drop):
  - Because S5 `CommitBatch` writes the encrypted event to the durable `outbox_events` table *before* uploading, the caller does not lose metadata; S7 stops starting new uploads if outbox growth is unbounded, preserves `transfer_queue`, and returns a clear error.
- **On `transfer_queue` cleanup:** Entries are removed from `transfer_queue` only *after* `CommitBatch` succeeds locally (and durable outbox entry is written).

---

## 6. Download Pipeline (`Pull`) & Smart Read Coalescing

### Stage 1: Plan & Replica Selection
- If `SyncFirst` is true, runs `Manifest.Sync(ctx)`.
- Lists live entries (`KindFile`) under `RemotePrefix` from S5 `Index`, applies `Include`/`Exclude`.
- Resolves each logical file to a safe local destination path (`filepath.Join(LocalRoot, filepath.FromSlash(relPath))`), rejecting any symlink escape or `..` traversal.
- Skips files already present locally with matching `(Size, ModTimeNS)` (or matching keyed `BLAKE3` when `ChecksumVerify` is true).
- Handles `Size == 0` files immediately (create empty file, set `mode`/`mtime_ns`).
- For every referenced `BlobID`, picks the best replica from `Index.GetBlobLocations(blobID)`:
  1. Prefer `BlobGCLive` replicas (stable deterministic order, optionally preferring local cache hits).
  2. Never select `BlobGCDeleted`.
  3. Fallback to `BlobGCRetiring` only if zero live replicas exist (emit warning event).

### Stage 2: Smart Coalescing Planner (`planner.go`)
Groups all requested `(entry, refIndex, BlobRef)` spans by `BlobID`:

| Plan Kind | Condition | Execution Strategy |
|-----------|-----------|--------------------|
| **`PlanFullPack`** | `requestedBytes / blobPlainSize >= CoalesceRatio` (0.45) **OR** `entryCount >= CoalesceMinEntries` (4) **OR** `!store.Capabilities().SupportsRange` **OR** `blobKind == BlobStandalone` | `store.Get` once, decrypt sequentially frame-by-frame, scatter-write all requested entries in a single pass. |
| **`PlanRangePack`** | Sparse pack hit (`< 45%` bytes and `< 4` entries) and `SupportsRange` | Compute `pack.FrameRangeForRef` for each ref, sort by `FirstFrame`, merge adjacent/overlapping frame spans when gap `<= RangeMergeGap` (512 KiB), issue `store.GetRange`, decrypt only those frames with `crypto.DecryptFrameAt`, scatter-write matching entries. |
| **`PlanChunked`** | Entry has `len(Refs) > 1` (multi-chunk file `>= 64 MiB`) | Download chunks in parallel into a single `<dest>.ghdrive-part` file using `os.File.WriteAt(offset)`, record completed chunk bitset in `transfer_queue`, verify full-file `ContentHash` before atomic `os.Rename`. |

> **Important subtle edge case:** A single large file (`>= 64 MiB`) might reference a chunk blob that happens to be deduplicated across two destination files. The planner should either copy from the first completed local file (local clone optimization) or download once and fan-out to both targets.

### Stage 3: Safe Writing, Integrity & Resume
- Every target file is written to a temp sibling `<dest>.ghdrive-part` (or unique hidden temp for single-pass small files).
- Each extracted ref / file is verified via keyed `BLAKE3-256` (`pack.ExtractAndVerify` / `pack.CopyAndVerify`) **before** renaming `<dest>.ghdrive-part` → `<dest>`.
- On hash mismatch: delete corrupt temp part (never leave corrupt data at final path), record `TransferError`, do not silently overwrite existing good file.
- After `os.Rename`: restore `mtime_ns` (`os.Chtimes`) and safe permission bits (`os.Chmod` masking setuid/setgid).
- For `PlanFullPack` / `PlanRangePack` scatter-writes, an entry may finish while other entries in the pack are still streaming; each file's temp handle is closed and renamed immediately once verified so open FDs stay bounded (e.g., max 64 concurrent open temp writers, spilling or sequencing if a pack holds hundreds of tiny files).

### Streaming Single File (`StreamFile`)
- Opens a single logical file from S5 `Index`.
- Zero-byte file → returns immediately (`0` bytes written).
- Single-ref pack/standalone → uses `FrameRangeForRef` + `GetRange` (if `SupportsRange`) or `Get` → streams decrypted bytes to `w` while verifying keyed `BLAKE3-256`.
- Multi-chunk file → streams chunks sequentially (or bounded prefetch) to `w`, verifying each chunk or full-file digest.

---

## 7. Temp File Hygiene & Cancellation

- All staging temp files live under `Config.CacheDir/tmp/` with mode `0600` and prefix `ghd-stage-`.
- On `Engine` startup (or `CleanupTemp()`), stale temp files older than `24h` can be pruned without touching `.ghdrive-part` files in user destination directories.
- Respects `context.Context` cancellation cleanly:
  - Stops dispatching new scan/pack/upload/download work immediately.
  - Waits for in-flight workers to release S6 `Slot`s and `Close()` temp files.
  - Flushes any already-uploaded blobs to S5 `CommitBatch` (using a short non-canceled grace context, e.g., `10s`) OR records them in `transfer_queue` so work is never wasted.

---

## 8. Progress & Structured Events

```go
type ProgressEvent struct {
    Time         time.Time `json:"time"`
    Phase        string    `json:"phase"` // "scan","diff","sync","pack","upload","commit","download","verify","done"
    LogicalPath  string    `json:"path,omitempty"`
    BlobID       string    `json:"blob_id,omitempty"`
    BytesDone    int64     `json:"bytes_done"`
    BytesTotal   int64     `json:"bytes_total"`
    FilesDone    int       `json:"files_done"`
    FilesTotal   int       `json:"files_total"`
    SpeedBPS     float64   `json:"speed_bps,omitempty"`
    Message      string    `json:"message,omitempty"`
    Err          string    `json:"error,omitempty"`
}
```

- Throttled (e.g. byte updates at most every `100ms`, phase/error transitions immediate) so S8 never wastes CPU rendering spam.
- Safe for concurrent invocation (serialized or single-goroutine emitter).

---

## 9. Open Questions for Senior Engineer (DC)

1. **Packer error isolation & resume:** If a 64 MiB pack contains 50 small files and file #37 disappears or fails mid-read (`ENOENT`/`EIO`), should we:
   - (a) Pre-stage/copy each small file's read into `Packer` with rollback support on read error, or
   - (b) Have `Packer.Add` return a partial-read error and discard/rebuild the pack skipping that file?
   Also, should partially filled packs persist in `transfer_queue` across restarts, or only **flushed** packs?
2. **Large-file partial commit vs all-or-nothing:** For a 10 GiB file (160 chunks), we checkpoint uploaded chunk indices in `transfer_queue.done_chunks_blob` so resume works. Confirm we should **only** emit the file's `OpPut` once all 160 chunks are uploaded and verified — never emit partial file entries.
3. **Coalescing thresholds & FD cap:** Are `CoalesceRatio = 0.45`, `CoalesceMinEntries = 4`, `RangeMergeGap = 512 KiB`, and a bounded open-FD cap of `64` during scatter-write the right sweet spot for GitHub CDN + Termux `android/arm64`?
4. **Partial failure during `Push` commit:** When `CommitBatch` fails after 100 blobs are already uploaded to GitHub Releases:
   - S5 persists the encrypted event in `outbox_events` *before* uploading, so metadata is safe locally.
   - Should `Push` keep going up to a configurable max outbox size, or **fail fast** immediately so the user doesn't upload 20 GiB of uncommitted blobs while offline?
5. **Dedup verification for remote-only live blobs:** If `blob_locations` says `(blobID, vol)` is `BlobGCLive`, trusting it saves 1 `Head` per blob. Is there any case where S7 should double-check `Head` before deduping (e.g., if the last `Sync` is stale or after a `fsck` warning)?
6. **Concurrent `Push` + `Pull` & `manifest.lock`:** Should `Engine` allow read-only `Pull`/`StreamFile` concurrently with `Push` (releasing `manifest.lock` between `CommitBatch` calls), or serialize them per `StateDir`?
7. **S3 `GetRange` vs full-file retry:** On `GetRange` failure (e.g. CDN drops mid-range or returns non-206), should S7 retry `GetRange` with backoff and then gracefully fall back to `Get` full blob, or fail the blob?
8. **Offline outbox GC guard (S6 Contract #3):** Exact mechanism to check before flushing stale outbox events on reconnect — should `Engine.Push` run `Manifest.Sync` first, scan local `outbox_events`, and inspect `blob_locations.gc_state` before pushing each queued event?

---

## 10. Planned Verification & Regression Suite

1. **End-to-end roundtrip (`LocalFSStore`):** empty files, tiny packed files, standalone 16–64 MiB (scaled in test), chunked >=64 MiB (scaled in test), nested dirs, Unicode filenames.
2. **Dry-run guarantees:** zero remote `Put` calls, zero `outbox_events`, zero local file writes on `Pull`.
3. **Read coalescing correctness:**
   - Sparse pack pull triggers `GetRange` (verified via counting store wrapper).
   - Dense pack pull triggers exactly 1 `Get` for N files.
   - Adjacent range spans within `RangeMergeGap` merge into 1 HTTP `Range`.
   - Fallback to `Get` when `SupportsRange == false`.
4. **S6 Writer Contracts (adversarial):**
   - Never dedup against `BlobGCRetiring` or `BlobGCDeleted` blobs (must re-upload fresh).
   - Resumed `'uploaded'` chunk missing remotely (`store.Head` -> `ErrNotFound`) is transparently re-uploaded.
   - Offline outbox event referencing a remotely `deleted` blob is blocked.
5. **Crash/resume tests:**
   - Cancel mid-chunked upload → restart `Push` → already-uploaded chunks skipped, file completes and matches hash.
   - Cancel mid-chunked download → `.ghdrive-part` preserved → restart `Pull` → finishes without re-downloading completed chunks.
6. **Security / integrity regressions:**
   - Corrupt byte in downloaded pack/range/chunk fails keyed-`BLAKE3` check and never overwrites destination.
   - Remote entry path traversal / symlink destination escape rejected.
   - `DeleteRemote` never deletes files outside `RemotePrefix` or excluded by `--exclude`.
7. **Termux build & checks:**
   - `CGO_ENABLED=0 go test -count=1 ./...`
   - `go vet ./...`
   - `CGO_ENABLED=0 go build -o bin/ghdrive ./cmd/ghdrive`
