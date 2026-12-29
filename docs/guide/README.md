# GHDrive User Guide

Welcome! **GHDrive** turns a **private GitHub repository** into your own encrypted personal backup drive.

Think of it like a locked digital locker inside GitHub's Releases page: you drop files in from your computer or Android phone (Termux), GHDrive locks them **on your device first**, and later you can browse and grab them back from any of your devices.

> **Try it in 2 minutes (no GitHub account needed)**
>
> Test the whole app safely using a local folder as a pretend locker:
>
> ```sh
> # 1. Create a tiny test folder with one file
> mkdir -p ./my-test-files && echo "hello ghdrive" > ./my-test-files/note.txt
>
> # 2. Initialize a pretend locker (using a local folder instead of GitHub)
> GHDRIVE_KEY=demo-passphrase ghdrive --local-store ./my-locker init
>
> # 3. Upload, browse, and restore
> GHDRIVE_KEY=demo-passphrase ghdrive --local-store ./my-locker push ./my-test-files
> GHDRIVE_KEY=demo-passphrase ghdrive --local-store ./my-locker ls -r
> GHDRIVE_KEY=demo-passphrase ghdrive --local-store ./my-locker pull "" ./restored
> ```
>
> When you're done playing, just delete `./my-test-files`, `./my-locker`, and `./restored`. Nothing touched the internet.

---

## Good Fit vs. Not a Fit

GHDrive is great for some jobs and intentionally *not* built for others:

- **Great fit:** personal backups, photos, documents, project archives, encrypted notes, and syncing folders between your laptop and phone.
- **Great fit:** keeping files private on GitHub without trusting GitHub with the contents.
- **Not a fit:** real-time "cloud folder" mounting (like Dropbox/Google Drive auto-syncing every keystroke) — you run `push`, `pull`, and `sync` when you want.
- **Not a fit:** streaming huge 1 TB video libraries or using a public repo to hide *that* you're uploading (a public repo still reveals file counts, rough sizes, and upload times).

---

## Reading Order

1. **[01 — Setup](01-setup.md):** Install GHDrive (Linux, Windows, Termux), create your private GitHub repo + token, and run your first real backup.
2. **[02 — Everyday Use](02-everyday-use.md):** The commands you'll use 90% of the time (`push`, `pull`, `sync`, `ls`, `tree`, `find`, `stat`, `cat`, `mv`, `rm`).
3. **[03 — Multiple Devices & Restore](03-multi-device-and-restore.md):** Adding a second device safely, restoring onto a brand-new machine, rotating an expired token, and rebuilding a lost index.
4. **[04 — Features & Maintenance](04-features-and-maintenance.md):** Ignore rules, filter ordering, resume & safe Ctrl+C, health checks (`status`, `fsck`, `repair`), space cleanup (`compact`, `gc`), offline mode, `--json`, and shell completion.
5. **[05 — How It Works](05-how-it-works.md):** Plain-English explanation with simple diagrams (no scary math).
6. **[06 — Safety & Troubleshooting](06-safety-and-fixes.md):** First-day safety checklist, real error → fix table, and plain-English exit codes.
7. **[07 — Command Cheat Sheet](07-cheatsheet.md):** One-page copy-paste reference grouped by task + the 5 most common traps.

---

## Quick Words (Mini Glossary)

- **Vault:** Your encrypted backup space living inside one GitHub repository's Releases page.
- **Passphrase (`GHDRIVE_KEY`):** The master password that locks and unlocks everything. **If you lose it, nobody can recover your files.**
- **Token (`GHDRIVE_TOKEN`):** A special GitHub password (a *fine-grained personal access token*) that lets GHDrive talk to **only** that one backup repo.
- **Device ID (`GHDRIVE_DEVICE_ID`):** A random short tag (like `a1b2c3d4e5f60718`) that tells each computer/phone apart. Let GHDrive create a fresh one per device — **never copy it from another device**.
- **Local index:** A small notebook file saved on your device that remembers what's in your vault so commands like `ls` and `find` feel instant.
- **Tombstone:** A tiny "this file was deleted" note. Keeping it stops an old offline device from accidentally bringing deleted files back to life.
- **Dry-run:** Preview mode. Commands like `gc`, `repair`, and `--dry-run` show what *would* happen without touching a single file.

---

Next: **[01 — Setup →](01-setup.md)**
