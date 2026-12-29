# GHDrive System Architecture Specs (S1–S9)

Locked v2 engineering specifications for every GHDrive subsystem, ordered from the foundation up.

> **Looking for the beginner-friendly guide instead?** See **[docs/guide/](../guide/README.md)**.
> For the high-level overview, see **[docs/ARCHITECTURE.md](../ARCHITECTURE.md)**.

## Subsystem Index

| ID | Spec | Package / Scope | Status | Summary |
|----|------|-----------------|--------|---------|
| **S1** | [s1-config-identity.md](s1-config-identity.md) | `internal/config` | Locked v2 (Implemented) | Stdlib `.env.local` parser, `Secret` wrapper, `*_FILE`, `ParseSize`, atomic `device_id`, `.ghdriveignore` |
| **S2** | [s2-crypto-engine.md](s2-crypto-engine.md) | `internal/crypto` | Locked v2 (Implemented) | `Argon2id` + `HKDF-SHA256`, 112 B header, 4 MiB `XChaCha20-Poly1305` frames, `DecryptFrameAt`, keyed `BLAKE3-256` |
| **S3** | [s3-storage-backends.md](s3-storage-backends.md) | `internal/storage` | Locked v2 (Implemented) | Frozen `BlobStore` (`LocalFSStore` + `GitHubReleaseStore`), CDN downloads, AIMD pacer, LRU + `singleflight` cache, `IdleTimeoutReader` |
| **S4** | [s4-chunker-packfiles.md](s4-chunker-packfiles.md) | `internal/pack` | Locked v2 (Implemented) | `GHPK` v1 footer, 3-tier placement (`Empty`/`Pack`/`Standalone`/`Chunked`), hybrid 4 MiB alignment, intra-pack dedup |
| **S5** | [s5-manifest-index.md](s5-manifest-index.md) | `internal/manifest` | Locked v2 (Implemented) | Pure-Go SQLite (`v3`), HLC, `SeqSet`, `GHM1` TLV + gzip, `meta-vault`, `manifest.lock`, durable outbox & sync |
| **S6** | [s6-volume-gc.md](s6-volume-gc.md) | `internal/volume` | Locked v2 (Implemented) | Lock-free-I/O volume allocator (`vol-<devID>-NNNNN`), two-phase dry-run-first GC, `fsck` / `--deep`, `repair`, `status` |
| **S7** | [s7-transfer-engine.md](s7-transfer-engine.md) | `internal/engine` | Locked v2 (Implemented) | `SyncPull → OutboxGuard → FlushOutbox`, `GHC1` checkpoints, `TempBuffer`, `os.Root` containment, frame-aligned coalescing, `.ghdrive-part` resume |
| **S8** | [s8-cli-surface.md](s8-cli-surface.md) | `internal/cli`, `internal/logx`, `cmd/ghdrive` | Locked v2 (Implemented) | Cobra CLI, deterministic exit codes (`0/1/2/3/4/5/130`), two-stage signals, typed NDJSON, `vault_id` pinning, stdlib-only structured logging (`logx`) |
| **S9** | [s9-hardening-release.md](s9-hardening-release.md) | `.github/`, `test/`, `Makefile` | Locked v2 (Implemented) | Hardened CI/release workflows, integration & `//go:build live` smoke tests, pure-Go Linux/Windows/Android targets |

## Reading Path

- **Storage path:** `S1` → `S2` → `S3` → `S4`
- **Metadata & sync:** `S5` → `S6`
- **Execution & UX:** `S7` → `S8`
- **Verification & shipping:** `S9`
