# GHDrive

Encrypted, content-addressed file storage built on top of GitHub Releases.

GHDrive turns a GitHub repository's Releases page into a zero-knowledge, multi-device object store with `rclone`-inspired workflows (`push`, `pull`, `sync`, `ls`, `find`, `cat`, `fsck`, `gc`).

## Highlights

- **Zero-Knowledge Encryption:** Client-side streaming `XChaCha20-Poly1305` AEAD in 4 MiB authenticated frames, envelope encryption, and keyed `BLAKE3` content hashing.
- **GitHub-Limit Native:** Fixed **64 MiB** chunks for large files + **64 MiB** packfiles for small files, with automatic release rollover at **950 assets** per volume (safely under GitHub's 2 GiB/asset and 1,000-asset/release limits).
- **Lock-Free Multi-Device Writes:** Append-only encrypted event logs merged via Hybrid Logical Clock (`HLC`) + per-device active data volumes (`vol-<devID>-NNNNN`).
- **Fast Retrieval & Batch Ops:** Local SQLite index for instant offline browsing, staged streaming upload pipeline, read-coalescing batch downloads, and crash-safe resume.

## Configuration

Copy `.env.local.example` to `.env.local` and provide your target repository, GitHub token, and encryption key. Never commit `.env.local`.

## Development Status

Scaffold stage. See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the complete system design and sequential subsystem build plan (S1–S9).

```sh
make build
make test
```

## License

TBD
