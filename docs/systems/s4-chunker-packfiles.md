# S4 Architecture: Chunker & Packfiles (`internal/pack`)

> **Status:** Locked v2 (Implemented & Verified)  
> **Depends on:** Go stdlib + **S1** (`internal/config`) + **S2** (`internal/crypto`) + `github.com/zeebo/blake3` (already in `go.mod`)  
> **Consumed by:** **S5** (Manifest & Local Index), **S6** (Volume Manager & GC), **S7** (Transfer & Batch Engine)  
> **Does NOT depend on:** S3 (`internal/storage`), S5 (`internal/manifest`), or SQLite.

---

## 0. Hardening Summary (v1 → Locked v2)

1. **Self-Describing `GHPK` v1 Binary Footer:** Every packfile appends an authenticated entry table (`Offset uint64`, `Length uint64`, `ContentHash [32]byte` = 48B/entry) plus a fixed 16-byte trailer (`Magic="GHPK"`, `Version=1`, `Flags=0`, `EntryCount`, `TableBytes`). Zero plaintext metadata leak (never stores filenames or `FileKey`). No redundant internal CRC is needed because S2's AEAD authenticates every frame.
2. **3-Tier Placement Threshold (`ClassifySize`):**
   - `size == 0`: `PlacementEmpty` (0 blobs, `EmptyEntry`).
   - `0 < size < 16 MiB`: `PlacementPack` (packed via `Packer`).
   - `16 MiB <= size < 64 MiB`: `PlacementStandalone` (single standalone blob).
   - `size >= 64 MiB`: `PlacementChunked` (fixed `64 MiB` chunks via `Chunker`).
3. **Hybrid `4 MiB` Frame Alignment:** Entries `< 1 MiB` pack tightly; entries `>= 1 MiB` pad zero bytes to the next S2 `4 MiB` frame boundary when `0 < remaining <= 512 KiB`. Already-aligned offsets (`mod == 0`) add `0` bytes.
4. **Intra-Pack Deduplication + Safe `packHash` Ordering:** `Packer` tracks `seen map[[32]byte]BlobRef` and rewinds staging bytes on duplicate hit (including rolling back temporary disk spill). `BlobID = BLAKE3_keyed(HashKey, full_pack_bytes)` is computed strictly at `Flush()` after appending the `GHPK` v1 footer.
5. **Bounded `4 MiB` RAM → Disk Spillover & Ownership Transfer:** Writes stay in memory up to `4 MiB`, then spill to a `0600` temp file in `TempDir` (`config.RepoCacheDir()`). On `Flush()`, staging ownership transfers to `*PackResult` and `Packer` resets cleanly for reuse.
6. **Strict `ParseFooter` / `ParseFooterBytes` Bounds Checking:** Rejects bad magic/version/flags, zero count, count above cap, `uint32` table-size mismatches, zero-length entries, out-of-bounds slices, and overlapping/out-of-order entries with `ErrBadFooter`.

---

## 1. Module Layout

```text
internal/pack/
├── errors.go          # Sentinel errors (ErrInvalidSize, ErrInvalidOptions, ErrPackFull, ErrBadFooter, ...)
├── types.go           # ChunkAlgoFixed64MPack, Options, PlacementMode, ClassifySize, EmptyEntry, BlobRef, EntryMeta, ChunkInfo
├── format.go          # GHPK v1 Footer encode/decode + ParseFooter / ParseFooterBytes
├── chunker.go         # PlanSeekable (two-pass, zero extra copy) + SplitStream (disk-staged chunks)
├── packer.go          # Reusable Packer (hybrid alignment, intra-pack dedup, 4 MiB RAM -> disk spill)
├── reader.go          # FrameRangeForRef, CopyAndVerify, ExtractAndVerify
├── pack_test.go       # Boundaries, chunker parity, alignment, dedup, spillover/0600 cleanup
└── regression_test.go # Footer tamper matrix, no FileKey leak, S2 FrameRange end-to-end, rollback, reuse
```

---

## 2. Sentinel Errors (`errors.go`)
`ErrInvalidSize`, `ErrInvalidOptions`, `ErrEntryTooLarge`, `ErrPackFull`, `ErrPackClosed`, `ErrHashMismatch`, `ErrBadFooter`, `ErrInvalidRef`.
