# 04 — Features & Maintenance

Once your daily backups are running, here are the features that keep your vault clean, fast, and dependable.

---

## Skipping Junk Files (`.ghdriveignore` & Filters)

Create a `.ghdriveignore` file in the folder you're backing up to skip temporary/cache files automatically (one pattern per line, `#` for comments):

```text
# Skip build junk and temp files
node_modules/
*.tmp
*.log
.DS_Store
```

Disable it temporarily with `--no-ignore`.

You can also filter right on the command line with `--include`, `--exclude`, and `--filter`:

> **Heads-up: filter order matters!**
> Rules run **left-to-right**, and the **first matching rule wins**:
>
> ```sh
> # Keep keep/** even though it has .tmp files inside:
> ghdrive push ./work work --include "keep/**" --exclude "*.tmp"
>
> # Different result! *.tmp is excluded BEFORE keep/** is checked:
> ghdrive push ./work work --exclude "*.tmp" --include "keep/**"
> ```
>
> With `--filter`, prefix each pattern with `+ ` (include) or `- ` (exclude), e.g., `--filter "+ *.jpg" --filter "- *"`.

---

## Interrupted Transfers & Two-Stage Ctrl+C

- **Downloads resume automatically:** Interrupted downloads save progress in `.ghdrive-part` files so the next `pull` picks up where it left off.
- **Large uploads checkpoint automatically:** Even if a big folder transfer stops midway, already-uploaded chunks are remembered.
- **Two-stage `Ctrl+C`:**
  - **First press:** stops starting new uploads and cleanly saves/commits everything that already finished.
  - **Second press:** aborts immediately while keeping resume checkpoints intact.

---

## Checking Vault Health (`status`, `fsck`, `repair`)

### `status` — Quick usage snapshot

```sh
ghdrive status          # Fast local index summary
ghdrive status --sync   # Also sync and check remote volume counts
```

Typical output looks like:

```text
Logical files:   1,248 (4.2 GiB)
Physical blobs:  112 (3.9 GiB, dedup: 1.08x)
Pending outbox:  0
Quarantined:     0
```

### `fsck` — Audit vault integrity

```sh
ghdrive fsck --local-only   # Fast check of local index only (no internet needed)
ghdrive fsck                # Structural check against vault metadata
ghdrive fsck --deep         # Downloads and verifies decryption + checksums of data
```

Add `--strict` if you want warnings (not just critical errors) to return exit code `4` — handy for scripts.

### `repair` — Fix missing blob location rows

If `fsck` reports missing location pointers for blobs that still exist, preview first and then run with `--execute`:

```sh
ghdrive repair             # Dry-run preview (changes nothing)
ghdrive repair --execute   # Actually write repaired locations
```

---

## Compacting History (`compact`)

Every change you make adds a tiny encrypted event note. Over time, `compact` rolls them into one fresh snapshot so new devices sync faster:

```sh
ghdrive compact
```

> **Why deleted-file notes ("tombstones") stay by default:**
> `compact` keeps tombstones forever unless you explicitly pass `--purge-before <RFC3339-timestamp>`. Purging tombstones is **irreversible across devices** — if an old offline device wakes up later with a copy of that deleted file, it could resurrect it! Only use `--purge-before` when all your devices are caught up.

---

## Freeing Up Space Safely (`gc`)

> **CRITICAL SURPRISE: `ghdrive gc --yes` does NOT delete anything!**
> - `gc` is **always a dry-run** unless you pass **`--execute`**.
> - `--yes` only skips the interactive confirmation prompt — it does *not* turn deletion on.

```sh
# Step 1: ALWAYS preview first (safe, changes nothing)
ghdrive gc
```

Example dry-run output:

```text
GC mode: dry-run (pass --execute to apply changes)
Blobs to retire: 3
Blobs to sweep:  0 (waiting for 7-day grace period)
```

```sh
# Step 2: Run for real
ghdrive gc --execute

# For scripts (skip confirmation prompt AND actually execute):
ghdrive gc --execute --yes
```

Helpful flags when you need them: `--grace`, `--blob-grace`, `--snap-grace`, `--event-grace`, `--max-deletes`, `--prune-duplicates`, `--min-keep-snapshots`. Avoid `--unsafe-zero-grace` unless you are *certain* no other device is offline.

---

## Offline Mode, Logging, Scripting (`--json`), & Shell Completion

- **Offline sandbox:** Pass `--local-store /path/to/dir` to any command to use a local folder instead of GitHub Releases. Great for testing scripts or practicing `gc`.
- **Live progress & hotkeys:** In interactive terminals, `push` and `pull` show a live multi-line progress bar (auto-compacting on narrow Termux screens and respecting `NO_COLOR`). Press **`p`** to pause/resume new work, **`v`** to cycle log verbosity (`NOTICE` → `INFO` → `DEBUG`), **`d`** to toggle compact one-line mode, **`?`** to toggle the key hint, or **`q` / `Ctrl+C`** for graceful two-stage cancel. Control it with `-P`/`--progress`, `--no-progress`, `--progress-interval` (`100ms`–`10s`), `--stats` (non-TTY periodic log interval, default `1m`, `0` = milestones only), `--stats-one-line`, and `--no-interactive`.
- **Bandwidth, API pacing, quotas & ordering:** Limit speed with `--bwlimit 5MiB` or asymmetric `--bwlimit 10MiB:2MiB` (`up:down`), smooth API calls with `--tpslimit <float>` (`--tpslimit-burst <int>`), cap mobile-data runs with `--max-transfer 2GiB --cutoff-mode soft|hard|cautious` (clean exit `6`, never triggers `--delete`), and control dispatch order with `--order-by size,asc` (or `name`/`modtime`, `asc`/`desc`). Inspect offline space usage and dedup savings anytime with `ghdrive du [prefix]`.
- **Zero-copy backup history:** Add `--backup-dir _bak` (optionally with `--suffix .old` and `--suffix-keep-extension`) to `push` to move overwritten or `--delete`d remote files into `_bak/` without re-uploading a single byte. `_bak/` is always protected even if you pass `--delete-excluded`.
- **Smart filters:** Filter `push`, `pull`, and `check` by size (`--min-size`, `--max-size`, with `0` matching empty files only), case-sensitive age (`--min-age`, `--max-age` supporting `ms, s, m, h, d, w, M` [30d], `y`, or `YYYY-MM-DD`/RFC3339), and directory marker files (`--exclude-if-present .nobackup`). Filtered-out remote files are preserved during `push --delete`.
- **Offline integrity diff (`ghdrive check`):** Compare a local folder against the cached manifest using keyed BLAKE3-256 (0 network calls once vault header is cached) with `--sync`, `--one-way`, `--fast` (size+mtime), `--size-only`, and report files (`--match`, `--differ`, `--missing-on-src`, `--missing-on-dst`, `--combined`). Exits `4` if any file differs or is missing.
- **Verified self-update (`ghdrive selfupdate`):** Checks GitHub Releases (`--check`), verifies `SHA256SUMS.txt` over host-pinned HTTPS, extracts safely, self-tests `version --json`, and swaps the binary atomically (supports Linux, Windows, Termux; refuses downgrades without `--version` + `--allow-downgrade`).
- **Read-only browser & media server (`ghdrive serve http|webdav`):** Browse encrypted files and scrub video via HTTP `Range` requests with a bounded, zeroed-on-exit 64 MiB frame cache (`--cache-max-ram`). Set auth via `--user` + `--pass-file`, `GHDRIVE_SERVE_PASS`, or prompt (never a `--pass` flag). Non-loopback binds refuse to start without auth unless `--allow-no-auth` is passed. Active web files (`.html`/`.svg`/`.js`) are served sandboxed as attachments to block XSS, and `Host` checks block DNS rebinding.
- **Full web file manager (`ghdrive gui`):** Launches an embedded **`rclone-web` v1.2.3** UI (MIT, single binary — zero external setup) backed directly by your GHDrive vault. Defaults to **read-write** on loopback (`127.0.0.1:0`) with a one-time ephemeral password printed to stderr (pass `--read-only` to disable mutations). Supports drag-and-drop uploads (coalesced into packed blobs before returning `200 OK`), `mkdir`, rename/move, zero-copy vault copy, delete/purge, single-file download, and streaming `zip.Store` folder downloads. Local filesystem browsing is disabled by default unless you opt in with `--allow-local-root <dir>` (jailed, blocking config/state/cache dirs).
- **Structured logging:** GHDrive defaults to quiet `NOTICE` logs on stderr. Use `-v` (`INFO`), `-vv` (`DEBUG`), `-q` (`ERROR`), `--log-level`, `--log-format`, or `--log-file <path>` (auto-rotating `0600` file, `50MiB` / 3 backups) to capture detailed logs — tokens, passphrases, and signed URLs are automatically redacted.
- **Machine-readable output:** Add `--json` to commands (`ls`, `stat`, `status`, `doctor`, `fsck`, etc.) for clean JSON/NDJSON on stdout (stderr stays pure for error JSON unless you also pass `-v`/`--log-level`). Remember: `cat` refuses `--json`.
- **Shell autocompletion:** Enable tab-completion for `bash`, `zsh`, `fish`, or `powershell`:
  ```sh
  ghdrive completion bash > ~/.local/share/bash-completion/completions/ghdrive
  # or: zsh, fish, powershell (see ghdrive completion --help)
  ```

---

## Performance & Auto-Tuning

GHDrive automatically tunes itself for your device when you leave transfer flags unset:

- **Device-aware defaults:** Reads your CPU count and available RAM (`/proc/meminfo` on Linux/Android) to choose safe `--workers` (2–8) and `--max-ram-buffer` (4 MiB on tight-RAM devices up to 64 MiB when ≥ 2 GiB is free, keeping full packs in RAM instead of spilling to flash storage).
- **Parallel pack staging & unified upload pool:** Small files (`< 64 MiB`) are read and BLAKE3-hashed in parallel into deterministic 64 MiB packs while sealed packs and large files (`≥ 64 MiB`) upload concurrently through one shared worker pool.
- **Multi-TCP bulk transport:** API calls stay multiplexed on HTTP/2 while bulk asset uploads/downloads use dedicated HTTP/1.1 TCP connections with 256 KiB socket buffers so one dropped Wi-Fi packet doesn't stall every worker.
- **ETag caching on Releases:** `ListVolumes` sends `If-None-Match` and reuses cached pages on `304 Not Modified` to speed up repeated syncs and save API bandwidth.

Explicit `--workers`, `--checkers`, and `--max-ram-buffer` flags always override auto-tuned defaults.

[← 03 — Multi-Device & Restore](03-multi-device-and-restore.md) · Next: **[05 — How It Works →](05-how-it-works.md)**
