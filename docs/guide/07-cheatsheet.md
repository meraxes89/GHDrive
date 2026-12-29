# 07 — Command Cheat Sheet

Grouped by what you're trying to do. Every command and flag matches `ghdrive <cmd> --help`.

---

## Setup & Diagnostics

```sh
ghdrive init                          # Create a new vault (ONCE per repo)
ghdrive init --allow-public-repo      # Only if you intentionally accept a public repo
ghdrive doctor                        # Check config, local index, and GitHub connection
ghdrive version                       # Show version & build info
```

## Backup & Restore

```sh
ghdrive push ./photos photos                        # Upload folder
ghdrive push ./photos photos --dry-run              # Preview upload
ghdrive push ./docs docs --delete --dry-run         # Preview mirror delete
ghdrive push ./docs docs --delete                   # Mirror folder (deletes absent remote files)
ghdrive push ./docs docs --checksum                 # Full content check instead of size/mtime
ghdrive push ./docs docs --mtime-tolerance 2s       # Good for Termux / SD / USB drives
ghdrive push ./docs docs --workers 2 --max-ram-buffer 4MiB   # Low-memory profile (phones)
ghdrive push ./work work --include "keep/**" --exclude "*.tmp"  # Ordered filter rules

ghdrive pull photos ./restored-photos               # Restore one folder (2 args required)
ghdrive pull "" ./everything                        # Restore ENTIRE vault (root = "" or .)
ghdrive pull . ./everything                         # Same as above
ghdrive pull docs ./docs --no-overwrite             # Keep existing differing local files
ghdrive pull docs ./docs --no-sync                  # Skip syncing before downloading
```

## Browse (Local-First — Add `--sync` for Fresh Data)

```sh
ghdrive ls                         # List top-level entries
ghdrive ls -l -r --sync            # Sync, then list everything with size & date
ghdrive tree --depth 2             # Folder tree up to 2 levels deep
ghdrive find invoice               # Search names (case-insensitive substring)
ghdrive find "*.pdf" --glob --type file --path docs
ghdrive stat docs/report.pdf       # Metadata, hash & blob locations
ghdrive cat docs/report.pdf > report.pdf   # Stream one file to stdout (refuses --json)
ghdrive status                     # Usage, dedup ratio, pending outbox, quarantine count
ghdrive status --sync              # Also query remote volume counts
```

## Move & Delete

```sh
ghdrive mv docs/old.pdf docs/new.pdf         # Rename/move (no re-upload)
ghdrive mv -f docs/a.pdf docs/b.pdf          # Overwrite destination if it exists
ghdrive rm docs/old.pdf                      # Delete one file (creates tombstone)
ghdrive rm -r archive/old --dry-run          # Preview recursive delete
ghdrive rm -r archive/old                    # Delete folder recursively
```

## Multi-Device & Recovery

```sh
ghdrive sync                       # Pull remote updates, guard outbox, push local events
ghdrive sync --recover-outbox      # Recover after an offline device hit a retired blob
ghdrive rebuild-index              # Rebuild local SQLite index from GitHub
ghdrive quarantine list            # Show quarantined manifest events
ghdrive inspect-event <tag> <asset>  # Power-user: decrypt & print one event/snapshot
```

## Maintenance

```sh
ghdrive fsck --local-only          # Fast local-only check (no network needed)
ghdrive fsck                       # Structural vault check
ghdrive fsck --deep                # Download & verify decryption + checksums
ghdrive fsck --strict              # Treat warnings as exit code 4

ghdrive repair                     # Dry-run: check missing blob locations
ghdrive repair --execute           # Fix missing blob locations

ghdrive compact                    # Roll old events into a new snapshot
ghdrive compact --purge-before 2026-01-01T00:00:00Z  # Irreversible across devices!

ghdrive gc                         # Dry-run: preview blobs to retire / sweep
ghdrive gc --execute               # Actually run GC (respects 7-day grace period)
ghdrive gc --execute --yes         # Script mode: execute AND skip prompt
```

## Scripting, Offline Testing & Completion

```sh
ghdrive --local-store ./test-vault init      # Offline sandbox (no GitHub needed)
ghdrive status --json                        # Machine-readable JSON/NDJSON on stdout
ghdrive --key-stdin status                   # Read passphrase from stdin
ghdrive --env /path/to/.env.local status     # Use a custom config file
ghdrive setup                                # Interactive setup wizard / lifecycle menu
ghdrive setup --show                         # Redacted summary of active config
ghdrive setup --rotate-token                 # Verify and update GHDRIVE_TOKEN only
ghdrive du [prefix]                          # Offline space usage, top files & dedup savings
ghdrive --bwlimit 5MiB push ./docs docs      # Cap speed (or --bwlimit 10MiB:2MiB up:down)
ghdrive --tpslimit 5 sync                    # Smooth GitHub API transactions/sec
ghdrive push ./docs docs --max-transfer 2GiB --cutoff-mode soft   # Stop cleanly at quota (exit 6)
ghdrive push ./docs docs --order-by size,asc # Upload smallest files first
ghdrive -P push ./docs docs                  # Force live progress bar (hotkeys: p/v/d/?/q)
ghdrive --stats-one-line push ./docs docs    # Compact single-line TTY progress
ghdrive --stats 30s push ./docs docs         # Non-TTY periodic progress every 30s (0 = milestones)
ghdrive pull "" ./hdd --checkers 4           # Cross-device OTG resume with smart hash fallback
ghdrive push ./docs docs --backup-dir _bak --suffix .old --suffix-keep-extension  # Zero-copy rollback on overwrite/delete
ghdrive push ./photos photos --min-size 10KiB --max-age 3M --exclude-if-present .nobackup
ghdrive check ./docs docs                    # Offline BLAKE3 diff (exit 4 on diff; --fast / --size-only / --sync)
ghdrive selfupdate --check                   # Check GitHub Releases (install with --yes, SHA-256 + self-test)
ghdrive serve http --addr 127.0.0.1:8080     # Read-only web UI + video Range streaming (64 MiB frame cache)
ghdrive serve webdav --addr 127.0.0.1:8080 --user me --pass-file ./pw.txt  # Read-only WebDAV (Depth: 0|1)
ghdrive -v push ./docs docs                  # INFO logs (-vv for DEBUG, -q for ERROR only)
ghdrive --log-file ./ghdrive.log --log-file-format json sync   # Rotating 0600 JSON log file
ghdrive completion bash                      # Tab-completion (bash/zsh/fish/powershell)
```

---

## 5 Common Copy-Paste Traps

1. **`ghdrive gc --yes` does NOT delete anything.** You need **`--execute`** (`gc --execute --yes` to both execute and skip the prompt).
2. **`ghdrive pull photos` fails.** `pull` always wants **two** arguments: `ghdrive pull photos ./photos` (use `""` or `.` for the vault root).
3. **`ghdrive ls` looks out of date on device #2.** It reads your local cache until you run `ghdrive sync` or pass `--sync`.
4. **Filter order flips the result.** `--include "keep/**" --exclude "*.tmp"` keeps `keep/a.tmp`, while `--exclude "*.tmp" --include "keep/**"` skips it.
5. **Copying `.env.local` verbatim to device #2.** Never copy `GHDRIVE_DEVICE_ID` — only copy `GHDRIVE_REPO`, `GHDRIVE_TOKEN`, and `GHDRIVE_KEY`.

---

[← 06 — Safety & Troubleshooting](06-safety-and-fixes.md) · [Back to Start →](README.md)
