# Security Policy & Threat Model

## Zero-Knowledge Model

GHDrive encrypts all file payloads, packfile footers, filenames, directory trees, sizes, timestamps, and metadata events **on the client** before uploading to GitHub Releases.

### What Is Hidden
- File contents (4 MiB `XChaCha20-Poly1305` authenticated frames, per-blob context binding, random-access frame authentication).
- Filenames, directory hierarchy, and logical file metadata (stored only inside encrypted `GHM1` snapshots and deltas under `MetaKey`).
- Plaintext content hashes (keyed `BLAKE3-256` using the derived `HashKey`).
- Raw asset names on the data plane (`c_<64hex>.enc`).

### What Remains Visible to GitHub (and Anyone on a Public Repo)
- Release tags (`vol-<devID>-NNNNN`, `meta-<devID>-NNNNN`, `meta-snap-NNNNN`, `meta-vault`).
- Asset counts, approximate encrypted blob sizes, and upload/delete timestamps.
- `device_id` values (do **not** set `GHDRIVE_DEVICE_ID` to sensitive hostnames or personal names).

> **Always prefer a dedicated private repository.**

### Out of Scope
- **Availability & rollback by someone with repo write access:** An attacker holding write access to the GitHub repository can delete releases/assets or withhold newer events.
- **Compromised client endpoint:** If the device running `ghdrive` is compromised, local plaintext files, `StateDir/index.db` (unencrypted local cache), and runtime secrets are exposed.
- **Lost passphrase:** There is no recovery mechanism. Losing `GHDRIVE_KEY` makes all encrypted data permanently unrecoverable.

## Token & Secret Hygiene

- Use a **fine-grained Personal Access Token (PAT)** scoped strictly to **one dedicated private repository** with **`Contents: Read and write`** permission only.
- Never pass tokens or passphrases as CLI arguments (GHDrive intentionally has no `--token` or `--key` flags).
- Store `.env.local` with restrictive permissions (`chmod 600 .env.local`) and never commit it.
- On CI or non-TTY scripts, prefer `GHDRIVE_KEY_FILE` or `--key-stdin` over inline secrets in shell history.

## Reporting Vulnerabilities

Please report suspected security issues privately to the repository maintainer via GitHub Security Advisories rather than opening a public issue.
