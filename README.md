# GHDrive

Encrypted, content-addressed file storage built on top of GitHub Releases.

GHDrive turns a **dedicated private** GitHub repository's Releases page into a zero-knowledge, multi-device object store with `rclone`-inspired workflows (`push`, `pull`, `sync`, `ls`, `tree`, `find`, `stat`, `cat`, `rm`, `mv`, `status`, `compact`, `fsck`, `repair`, `gc`).

> **New here?** Start with the beginner-friendly **[User Guide (`docs/guide/`)](docs/guide/README.md)** — plain English, step-by-step setup, multi-device walkthrough, and troubleshooting.

## Highlights

- **Zero-Knowledge Encryption:** Client-side streaming `XChaCha20-Poly1305` AEAD in 4 MiB authenticated frames, Argon2id + HKDF subkeys, envelope headers, and keyed `BLAKE3-256` content addressing.
- **GitHub-Limit Native:** Fixed **64 MiB** chunks for large files + **64 MiB** packfiles (`GHPK` v1 footer) for small files, with per-device volume rollover at **950 assets** (headroom under GitHub's 2 GiB/asset and 1,000-asset/release caps).
- **Lock-Free Multi-Device Sync:** Append-only encrypted `GHM1` event deltas merged via Hybrid Logical Clock (`HLC`), compact `SeqSet` snapshots, and durable outbox-guarded sync (`SyncPull` → outbox GC guard → `FlushOutbox`).
- **Smart Retrieval & Safety:** Local pure-Go SQLite index (`modernc.org/sqlite`) for instant offline browsing, frame-aligned read-coalescing downloads, `.ghdrive-part` resume, `os.Root` containment, case-collision checks, and two-phase GC (`retire` → `sweep`).
- **Pure Go (`CGO_ENABLED=0`):** Single static binary across Linux, Windows, and Termux (`android/arm64`).

## Quick Start

### 1. Build

```sh
make build
./bin/ghdrive version
```

### 2. Configure

Copy `.env.local.example` to `.env.local` (never commit it) and set:

```sh
GHDRIVE_REPO=your-user/your-private-storage-repo
GHDRIVE_TOKEN=github_pat_...   # Fine-grained PAT: Contents Read & write on that single repo only
GHDRIVE_KEY=your-strong-passphrase
```

> **Strongly recommended:** Use a **dedicated private** repository. Even with strong encryption, a public repository exposes volume counts, approximate blob sizes, and upload timing.

### 3. Use

```sh
# Initialize a new encrypted vault
ghdrive init

# Upload & download (supports --dry-run, --json, ordered --include/--exclude/--filter)
ghdrive push ./photos photos
ghdrive pull photos ./restored
ghdrive push ./docs docs --delete --exclude '*.tmp'

# Instant offline browse (add --sync to refresh from remote)
ghdrive ls -r
ghdrive tree
ghdrive find invoice
ghdrive stat docs/report.pdf
ghdrive cat docs/report.pdf > report.pdf
ghdrive status

# Maintenance
ghdrive sync
ghdrive compact
ghdrive fsck              # add --deep for full ciphertext + BLAKE3 verification
ghdrive gc                # dry-run by default; pass --execute --yes to run
ghdrive doctor
```

You can test the full CLI completely offline using `--local-store <dir>`:

```sh
GHDRIVE_KEY=demo ghdrive --local-store /tmp/ghd-store init
GHDRIVE_KEY=demo ghdrive --local-store /tmp/ghd-store push ./src
```

## Exit Codes

| Code | Meaning |
|------|---------|
| `0` | Success (including `--dry-run` and `EPIPE` on streaming `stdout` commands) |
| `1` | Runtime / partial failure (network, rate limit, backpressure) |
| `2` | Usage, configuration, or authentication error |
| `3` | Conflict or safety gate blocked (`--delete` abort, retired outbox, tree conflict, symlink escape, GC blocked) |
| `4` | Integrity or verification failure (corrupt ciphertext, hash mismatch, `fsck` critical finding) |
| `5` | Not found |
| `130` | Interrupted (`SIGINT` / `SIGTERM`) |

## Termux (`android/arm64`) Notes

Building natively on Termux works cleanly with zero CGO/NDK:

```sh
CGO_ENABLED=0 go build -o bin/ghdrive ./cmd/ghdrive
```

If using a cross-compiled `android/arm64` binary and you encounter TLS CA lookup issues, point `SSL_CERT_FILE` to Termux's bundle (`$PREFIX/etc/tls/cert.pem`) or build natively with `go build`.

## Development & Tests

```sh
make fmt-check
make vet
make test          # CGO_ENABLED=0 go test -timeout=5m -count=1 ./...
make test-race     # Linux / CGO_ENABLED=1
make cross         # Pure-Go cross-compile matrix (4 targets)
make smoke-compile # Verify //go:build live smoke test compiles
```

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) and [docs/systems/](docs/systems/README.md) for subsystem architecture specs (S1–S9).

## License

Apache-2.0 — see [LICENSE](LICENSE).
