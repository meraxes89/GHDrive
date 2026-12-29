# 02 — Everyday Use

These are the commands you'll use almost every day. All remote paths inside GHDrive use forward slashes (`/`), even on Windows.

> **Important quirk to know on day one:**
> `ls`, `tree`, `find`, `stat`, and `status` read your **fast local index** by default. If you uploaded files from *another* device, run `ghdrive sync` first (or add `--sync`) so you see the latest list.

---

## Upload / Back Up (`push`)

Upload a file or folder into your vault:

```sh
# Upload ./photos into the remote folder "photos"
ghdrive push ./photos photos

# Preview what would be uploaded WITHOUT touching anything
ghdrive push ./photos photos --dry-run

# Keep remote folder matching local (deletes remote files absent locally)
# ALWAYS preview with --dry-run first!
ghdrive push ./docs docs --delete --dry-run
ghdrive push ./docs docs --delete
```

Unchanged files are skipped automatically using size and modification time. If you want a full cryptographic content check instead, pass `--checksum`. On Termux/SD/USB drives where timestamps jump by a second or two, pass `--mtime-tolerance 2s`.

---

## Download / Restore (`pull`)

> **Heads-up: `pull` always takes TWO arguments** — `<remote-prefix>` and `<local-dir>`.
> Use `""` (empty quotes) or `.` to mean "the top/root of the vault."

```sh
# Restore the remote "photos" folder into ./restored-photos
ghdrive pull photos ./restored-photos

# Restore the ENTIRE vault into ./everything
# Linux / Termux / bash:
ghdrive pull "" ./everything
# Windows PowerShell:
ghdrive pull "" C:\restore
# Or using dot:
ghdrive pull . ./everything

# Skip overwriting local files that already exist and differ
ghdrive pull docs ./docs --no-overwrite
```

By default, `pull` syncs with the remote vault first so you don't restore stale data. Add `--no-sync` only when you intentionally want to pull using your cached index.

---

## Sync With Other Devices (`sync`)

Pull changes made on your other devices, check pending local work, and push any waiting changes:

```sh
ghdrive sync
```

You don't need to run `sync` manually before every `push` or `pull` (they already handle syncing), but it's great right before browsing with `ls` or after coming back online.

---

## Browse Without Downloading (`ls`, `tree`, `find`, `stat`)

These are near-instant because they read your local index. Add `--sync` whenever you want fresh data from other devices:

```sh
# List top-level folders
ghdrive ls

# List everything recursively with sizes and dates
ghdrive ls -l -r --sync

# Pretty folder tree (limit depth with --depth)
ghdrive tree --depth 2

# Search by name (case-insensitive substring by default)
ghdrive find invoice
ghdrive find "*.pdf" --glob --type file --path docs

# Inspect one file (size, hash, where its encrypted pieces live)
ghdrive stat docs/report.pdf
```

---

## Stream One File (`cat`)

Read a single remote file straight to your terminal or redirect it into a local file:

```sh
ghdrive cat docs/report.pdf > report.pdf

# Peek at the first 20 lines of a text file cleanly (no broken-pipe error spam)
ghdrive cat notes/todo.txt | head -n 20
```

> `cat` intentionally refuses `--json` so binary files (PDFs, images, zips) are never accidentally wrapped or corrupted.

---

## Move, Rename & Delete (`mv`, `rm`)

Moving or renaming does **not** re-upload your file data — it only updates the vault's index:

```sh
# Rename a file
ghdrive mv docs/old-name.pdf docs/new-name.pdf

# Move a folder
ghdrive mv drafts archive/drafts

# Delete a single file
ghdrive rm docs/old-name.pdf

# Delete a whole folder (recursive)
ghdrive rm -r archive/old-stuff --dry-run
ghdrive rm -r archive/old-stuff
```

Deleting creates a tiny *tombstone* ("this file was deleted") instead of immediately ripping pieces off GitHub. That way, if your laptop is offline right now, it won't resurrect deleted files or crash later. See **[04 — Features & Maintenance](04-features-and-maintenance.md)** for when space is actually freed (`gc`).

---

[← 01 — Setup](01-setup.md) · Next: **[03 — Multi-Device & Restore →](03-multi-device-and-restore.md)**
