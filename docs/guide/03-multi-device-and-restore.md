# 03 — Multiple Devices & Restore

GHDrive is built so your laptop, desktop, and Android phone (Termux) can all share **one** encrypted vault safely — without overwriting each other's files.

---

## Adding a Second Device

> **CRITICAL — Do NOT do these two things on a second device:**
> 1. **Do NOT run `ghdrive init` again.** The vault already exists! `init` is only for a brand-new empty repo.
> 2. **Do NOT copy `GHDRIVE_DEVICE_ID` from your first device.** If two machines share the same `device_id`, they can write colliding volume/event names.

### Exact steps for device #2:

1. Install GHDrive on the second device ([01 — Setup](01-setup.md#step-1-install-or-build-ghdrive)).
2. Create a **new** fine-grained GitHub token just for this device (e.g., `ghdrive-phone`) — that way you can revoke one device without locking out the others.
3. Create `.env.local` on the second device copying **only**:
   ```sh
   GHDRIVE_REPO=your-username/my-backup-vault
   GHDRIVE_TOKEN=github_pat_new_token_for_this_device
   GHDRIVE_KEY=same-passphrase-as-device-1
   ```
   *(Leave `GHDRIVE_DEVICE_ID` unset — GHDrive automatically generates a fresh random ID for this machine.)*
4. Pull the vault index down:
   ```sh
   ghdrive sync
   ghdrive ls -r
   ```
5. Check health:
   ```sh
   ghdrive doctor
   ```

You're done! Both devices can now `push`, `pull`, and `sync` independently.

---

## Restoring Onto a Brand-New Machine

Lost your laptop or bought a new one? As long as you have your **repo name**, a valid **GitHub token**, and your **passphrase (`GHDRIVE_KEY`)**, everything comes right back:

1. Install GHDrive on the new machine.
2. Put `GHDRIVE_REPO`, `GHDRIVE_TOKEN`, and `GHDRIVE_KEY` in `.env.local` (leave `GHDRIVE_DEVICE_ID` unset).
3. Run:
   ```sh
   ghdrive sync
   ghdrive tree --depth 2
   ghdrive pull "" ./restored
   ```
   *(On Windows PowerShell: `ghdrive pull "" C:\restored`.)*

GHDrive downloads your encrypted table of contents, rebuilds the local index automatically, and decrypts your files byte-for-byte.

---

## Rotating an Expired (or Lost) GitHub Token

Expiring tokens **never** cause data loss:

1. Go to GitHub → **Settings** → **Developer settings** → **Personal access tokens** → **Fine-grained tokens**.
2. Generate a new token with **Only select repositories** → your vault repo → **Contents: Read and write**.
3. Replace `GHDRIVE_TOKEN=...` in `.env.local` on that device.
4. Run `ghdrive doctor` to confirm it works.
5. Delete/revoke the old token on GitHub.

---

## Rebuilding a Lost or Corrupted Local Index (`rebuild-index`)

If your local SQLite index gets damaged or you accidentally cleared app data on Termux (once you have **no** pending local uploads you need to save), you can rebuild it fresh from GitHub:

```sh
ghdrive rebuild-index
ghdrive status
```

If you're unsure whether everything on GitHub is intact afterward, run a deep check:

```sh
ghdrive fsck --deep
```

---

## What Happens When Two Devices Edit Offline?

- **Different files:** Both changes merge automatically when they sync — nothing is lost.
- **Same file:** The newer timestamp wins cleanly (using each device's clock with a tie-breaker so both devices agree on the exact same result).
- **One device deletes a file while another edits offline:** If the remote blob was already retired and swept away, the offline device pauses safely and shows an *outbox blocked* error instead of corrupting the vault. See **[06 — Safety & Troubleshooting](06-safety-and-fixes.md)** for the one-command recovery (`ghdrive sync --recover-outbox`).

> **Keep device clocks accurate!** Automatic date/time on phones and laptops prevents weird conflict or "future clock" quarantine warnings.

---

## Resuming a Pull on an External HDD (Tablet → Phone / OTG)

Plug the same external drive into a second device and run the same `ghdrive pull` command — no shared local database is needed:

- **Auto timestamp detection:** Before checking files, GHDrive probes the drive's timestamp precision (`1ns`, `10ms`, `1s`, or `2s` for FAT32/exFAT/Android OTG) unless you pass `--mtime-tolerance` explicitly.
- **Smart 3-tier checking (`--checkers`, default `4`):** Files with matching size and timestamp skip instantly with zero disk reads. If the timestamp drifted (e.g. FAT32 timezone shift), GHDrive verifies the keyed BLAKE3 hash instead of re-downloading, skips the file, and quietly heals the local timestamp so the *next* resume is instant (skip healing with `--no-update-modtime`; disable fallback hashing with `--no-hash-fallback`).
- **Large video/archive resume:** If a `>= 64 MiB` file was interrupted mid-download, the second device verifies completed chunks inside `<file>.ghdrive-part` and downloads only the missing ones.

---

[← 02 — Everyday Use](02-everyday-use.md) · Next: **[04 — Features & Maintenance →](04-features-and-maintenance.md)**
