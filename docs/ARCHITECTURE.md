# GHDrive Architecture

This document defines the architecture, invariants, and sequential subsystem plan for **GHDrive** — an encrypted, content-addressed object store backed by GitHub Releases.

---

## 1. Design Goals & Constraints

- **Target backend:** GitHub Releases
  - Hard asset size limit: **2 GiB per asset**
  - Hard asset count limit: **1,000 assets per release**
  - Primary and secondary API rate limits (especially on `uploads.github.com`)
- **Privacy:** Zero-knowledge client-side encryption. Filenames, directory structure, and plaintext content hashes must never appear in release names, tags, asset names, or git commits.
- **Note on public repos:** Even with strong encryption, a *public* repo exposes volume counts, asset counts, upload timing, and approximate blob sizes. A **private** repository is strongly recommended.
- **Concurrency:** Multiple devices must be able to read and write concurrently without distributed locks or lost updates.
- **UX:** `rclone`-inspired CLI. Users never inspect GitHub Releases directly.

---

## 2. High-Level Model

GHDrive strictly separates the **Logical Filesystem** from **Physical Storage**:

- **Logical Layer (Control Plane):** Versioned metadata describing paths, sizes, timestamps, hashes, and ordered blob descriptors (`{blob_id, offset, length}`). Stored as immutable encrypted snapshots and event deltas in `meta-*` releases and cached locally in SQLite.
- **Physical Layer (Data Plane):** Immutable, opaque encrypted blobs (`c_<id>.enc`) distributed across numbered per-device release volumes (`vol-<devID>-NNNNN`).

---

## 3. Subsystem Map (Build Order)

```mermaid
flowchart TD
    S1["S1: Config & Identity"] --> S2["S2: Crypto Engine"]
    S1 --> S3["S3: Storage Backends"]
    S2 --> S4["S4: Chunker & Packfiles"]
    S2 --> S5["S5: Manifest & Local Index"]
    S3 --> S5
    S3 --> S6["S6: Volume Manager & GC"]
    S5 --> S6
    S4 --> S7["S7: Transfer & Batch Engine"]
    S5 --> S7
    S6 --> S7
    S7 --> S8["S8: CLI Surface"]
    S8 --> S9["S9: Hardening & Phase 2"]
```

| # | Subsystem | Package | Responsibility |
|---|-----------|---------|----------------|
| **S1** | Config & Identity | `internal/config` | `.env.local` + env + flag loading, validation, stable `device_id`, cache path, `.ghdriveignore`. |
| **S2** | Crypto Engine | `internal/crypto` | `Argon2id` KDF, `HKDF` subkeys, envelope key wrapping, keyed `BLAKE3`, streaming 4 MiB frame `XChaCha20-Poly1305` AEAD + random-access frame decrypt. |
| **S3** | Storage Backends | `internal/storage` | `BlobStore` interface (`Put`, `Get`, `GetRange`, `Head`, `Delete`, `List`, `EnsureVolume`). Implementations: `LocalFSStore` (offline tests) + `GitHubReleaseStore` (rate limiter, `Retry-After` backoff, HTTP `Range`). |
| **S4** | Chunker & Packfiles | `internal/pack` | Fixed 64 MiB chunking for large files, 64 MiB packfiles for small files, keyed-`BLAKE3` blob addressing. |
| **S5** | Manifest & Local Index | `internal/manifest` | Versioned schema, Hybrid Logical Clock (`HLC`), append-only event log (`evt_*`), deterministic `LWW-Element-Map` merge, snapshot compaction (`snap_*`), local SQLite cache. |
| **S6** | Volume Manager & GC | `internal/volume` | Per-device active volume tracking (`vol-<devID>-NNNNN`), 950-asset soft cap rollover & seal, orphan detection, grace-period `gc`, `fsck` auditor. |
| **S7** | Transfer & Batch Engine | `internal/engine` | Staged upload pipeline, batched commits, smart read-coalescing download planner, `.ghdrive-part` resume, `--dry-run`, filters, progress/JSON events. |
| **S8** | CLI Surface | `internal/cli`, `cmd/ghdrive` | Thin Cobra wrapper: `init`, `push`, `pull`, `sync`, `ls`, `tree`, `find`, `cat`, `rm`, `mv`, `status`, `fsck`, `compact`, `gc`. |
| **S9** | Hardening & Phase 2 | `test/`, `.github/` | Live GitHub smoke tests, cross-platform builds, CI. Optional later: TUI (`browse`), local WebDAV/Web UI (`serve`), FastCDC chunker. |

---

## 4. Storage Layout & Sharding

- **Chunk & Pack Size:** Fixed **64 MiB** default (`chunk_algo: "fixed-64m-pack"`).
  - Files `>= 64 MiB`: split into fixed 64 MiB chunks.
  - Files `< 64 MiB`: packed sequentially into 64 MiB pack blobs; manifest stores `{blob_id, offset, length}`.
- **Volume Rollover:** Soft cap of **950 assets per release** (50-asset headroom below GitHub's 1,000-asset hard limit). At 64 MiB/blob, one release holds ~60 GiB.
- **Per-Device Active Volumes:** Each device writes exclusively to `vol-<devID>-NNNNN`, eliminating distributed locking and asset-cap race conditions during concurrent uploads. Reads are device-agnostic via the manifest's `blob_id -> release_tag` index.

---

## 5. Cryptography

- **KDF:** `Argon2id` derives a Master Key from user passphrase (or accepts a high-entropy key), with domain-separated subkeys via `HKDF`.
- **Envelope Encryption:** Per-blob/per-file Data Encryption Keys (DEKs) wrapped by the Master Key to support future key rotation without re-uploading data.
- **AEAD Framing:** `XChaCha20-Poly1305` in **4 MiB independent authenticated frames** so encryption/decryption runs in constant memory and HTTP `Range` reads can decrypt a single frame directly.
- **AAD Binding:** Format version, blob ID, and frame index are bound as Associated Data to detect reordering, swapping, or truncation.
- **Content Hashing:** Keyed `BLAKE3` provides integrity and single-owner deduplication without leaking plaintext hashes.

---

## 6. Multi-Device Metadata & Sync

- **Never use git commits** for metadata (avoids repo bloat and leaking history).
- **Append-Only Event Log:** Every commit writes an immutable encrypted delta `evt_<hlc>_<device_id>_<seq>.enc` into `meta-00001` (rolling over at 950 events).
- **Conflict Resolution:** Deterministic `LWW-Element-Map` per logical path ordered by `(hlc_timestamp, device_id)`.
- **Compaction:** Periodically squashes deltas into a base snapshot `snap_<seq>.enc`. Old snapshots and unreferenced blobs are cleaned only by explicit `gc` after a grace period.
- **Local SQLite Cache:** Powers instant offline `ls`, `tree`, `find`, `stat`, and tracks resumable transfer state (`pending -> uploaded -> committed`).

---

## 7. Transfer & Retrieval Pipelines

- **Batch Upload:** Bounded Go channel pipeline:
  `Scanner -> Diff/Filter -> Packer/Chunker -> Hash+Dedup -> Encrypt -> Uploader Pool -> Batched Committer`
  Checkpoints manifest deltas periodically (e.g., every 100 blobs or 60s + final flush) instead of once per file.
- **Batch Download (Read Coalescing):** Planner groups requested files by `blob_id`:
  - Dense pack hit (`>= ~40–50%` of blob or many files): fetch whole 64 MiB blob once, decrypt once, scatter-write all files.
  - Sparse pack hit: HTTP `Range` fetch of only the required 4 MiB AEAD frames.
  - Large files: parallel chunk downloads into `.ghdrive-part` offsets with atomic rename on verified completion.

---

## 8. Planned Go Dependencies

Kept minimal and CGO-free for clean cross-compilation:
- `github.com/spf13/cobra` — CLI commands
- `golang.org/x/crypto` — `argon2`, `chacha20poly1305`, `hkdf`
- `github.com/zeebo/blake3` — fast hashing & integrity checks
- `modernc.org/sqlite` — pure-Go SQLite index
