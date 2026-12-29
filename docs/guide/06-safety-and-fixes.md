# 06 — Safety & Troubleshooting

## First-Day Safety Checklist

- [ ] Your GitHub backup repository is **Private** (never use a public repo unless you accept metadata leakage).
- [ ] Your passphrase (`GHDRIVE_KEY`) is saved somewhere safe **outside** this device (like a password manager). **There is no "forgot password" button.**
- [ ] `.env.local` is **never** committed to Git and has `chmod 600 .env.local` on Linux/Termux.
- [ ] Your GitHub token is a **fine-grained token** limited to **only** the backup repo (`Contents: Read and write`).
- [ ] Each device has its **own** `device_id` (you did *not* copy `GHDRIVE_DEVICE_ID` between devices).
- [ ] You always run `ghdrive push --delete --dry-run`, `ghdrive rm -r --dry-run`, and `ghdrive gc` (dry-run) **before** deleting anything.
- [ ] You know **never** to delete `meta-vault` or `vol-*` Releases in the GitHub browser.

---

## Troubleshooting: Symptom → Cause → Fix

| Symptom | Likely Cause | Fix |
|---|---|---|
| **My second device doesn't show files I uploaded** | `ls` / `tree` / `find` / `stat` read the local cache by default | Run `ghdrive sync` or add `--sync` (e.g., `ghdrive ls -r --sync`). |
| **Nothing got deleted when I ran `gc --yes`** | `--yes` only skips the prompt; it does **not** turn dry-run off | Run `ghdrive gc` to preview, then `ghdrive gc --execute` (or `--execute --yes` for scripts). |
| **Every file re-uploads every time (Termux / USB / SD card)** | Shared/exFAT storage rounds timestamps by 1–2 seconds | Pass `--mtime-tolerance 2s` on `push`/`pull`. |
| **`Error: vault mismatch`** | Two different repos or `--local-store` paths are sharing one `--state-dir` | Use a separate `--state-dir` per vault/test store (or stop overriding `--state-dir`). |
| **`Error: quarantined event` / future clock** | Another device's clock is wrong or an event failed validation | Fix automatic date/time on all devices and inspect with `ghdrive quarantine list`. *(Power-users can inspect one event with `ghdrive inspect-event <tag> <asset>`.)* |
| **`Error: outbox blocked` / retired blob** | This device was offline and queued a reference to a blob another device already deleted & swept | Run `ghdrive sync --recover-outbox` to clear the blocked entry, then re-`push` any local file you still want stored. |
| **GitHub rate limit / slow transfers** | GitHub throttled API requests temporarily | GHDrive backs off and waits automatically. If it keeps happening, try fewer workers: `--workers 2`. |
| **`init` blocked on public repo or half-finished vault** | Repo is public (GHDrive refuses by default) or already contains `meta-vault` / `vol-*` | Switch the repo to **Private** in GitHub Settings. Only use `--allow-public-repo` if you knowingly accept public metadata. If `init` was interrupted, inspect `meta-vault` before retrying (and don't run `init` on an existing vault!). |
| **Lost local index / cleared Termux app data** | Local state folder was wiped | Run `ghdrive rebuild-index` (once you have no local pending uploads you need to keep), then `ghdrive status`. |
| **Case collision on Windows (`exit 3`)** | Linux uploaded two files differing only by case (e.g., `README.md` and `readme.md`) | Rename one of them with `ghdrive mv` before pulling on Windows. |
| **`push --delete` or `rm` refused to delete** | Built-in safety gate stopped a dangerous wipe (empty local root, scan error, or exceeding `--max-delete`) | Check what you passed! Ignored files stay untouched unless `--delete-excluded` is set. Only override `--allow-empty-root-delete` / `--allow-delete-on-scan-error` / `--max-delete` when you are 100% sure. |
| **TLS / certificate error on cross-compiled Termux binary** | Cross-compiled `android/arm64` couldn't find Termux's CA bundle | Run `export SSL_CERT_FILE="$PREFIX/etc/tls/cert.pem"` or build natively in Termux with `go build`. |
| **Permission denied running `ghdrive` on Android** | Binary was placed inside `/sdcard` (Android blocks execution there) | Move the binary into Termux home (`~`), run `chmod +x ~/ghdrive`, and run it from `~`. |

---

## Plain-English Exit Codes

If you write scripts or just see a number after a failure:

| Code | What it means |
|---|---|
| **`0`** | Everything worked (including `--dry-run` previews and piped `cat \| head`). |
| **`1`** | Temporary/runtime problem (network blip, rate limit, partial failure) — usually safe to retry. |
| **`2`** | Setup, usage, or login problem (wrong flag, missing arg, bad token, wrong repo). |
| **`3`** | **Safety gate stopped you** (case collision on Windows, blocked delete, outbox conflict, symlink escape, GC blocked). Read the message before retrying. |
| **`4`** | **Integrity problem** (wrong passphrase/corrupt data, checksum mismatch, `fsck` found a critical issue). |
| **`5`** | File or folder not found in the vault. |
| **`6`** | Cleanly stopped at your `--max-transfer` quota — safe to resume on the next run. |
| **`130`** | You stopped it with `Ctrl+C`. |

---

[← 05 — How It Works](05-how-it-works.md) · Next: **[07 — Command Cheat Sheet →](07-cheatsheet.md)**
