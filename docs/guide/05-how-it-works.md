# 05 — How It Works (Plain English)

No math degrees needed. Here is what GHDrive actually does behind the scenes so everything feels predictable and trustworthy.

---

## 1. Your Files Are Locked *Before* Leaving Your Device

Imagine mailing a letter inside a locked steel safe where **only you** have the combination. GitHub carries the safe, stores the safe, and hands the safe back later — but it can never peek inside.

Every file name, folder path, file content, and index entry is encrypted on your device using your passphrase (`GHDRIVE_KEY`) *before* anything is uploaded.

### What GitHub CAN See vs. CANNOT See

| GitHub **CAN** see | GitHub **CANNOT** see |
|---|---|
| That your repo exists (hidden if repo is **Private**) | Your file names or folder names |
| Number of Releases (`meta-vault`, `vol-<device_id>-00001`, ...) | File contents |
| Rough size of encrypted data blobs | Whether two files are photos, PDFs, or text |
| When you uploaded or deleted a blob | Your passphrase (`GHDRIVE_KEY`) |
| Your random `device_id` inside volume tag names | Your real name/hostname *(as long as you don't put it in `GHDRIVE_DEVICE_ID`)* |

---

## 2. How Big and Small Files Fit Inside GitHub's Limits

GitHub Releases have two hard limits: **2 GiB per file** and **1,000 files per Release**. GHDrive handles both automatically:

- **Tiny/small files** get bundled together into neat **64 MiB boxes** (*packfiles*) so 10,000 tiny notes don't spam GitHub with 10,000 tiny uploads.
- **Huge files** (bigger than 64 MiB) get sliced into **64 MiB pieces** (*chunks*) so they upload reliably and resume cleanly if your connection drops.
- **Volumes roll over automatically** before hitting 1,000 assets (at **950**), starting a fresh `vol-<device_id>-00002` Release.
- **Duplicate content is stored once:** if two files (or copies in different folders) are identical, GHDrive reuses the already-stored encrypted blob instead of uploading it again.

```mermaid
flowchart LR
    A["Your Files"] --> B{"Small or Large?"}
    B -- "Small files" --> C["Bundle into 64 MiB box"]
    B -- "Large file" --> D["Slice into 64 MiB pieces"]
    C --> E["Lock with your passphrase"]
    D --> E
    E --> F["Upload to vol-device-NNNNN Release"]
```

---

## 3. Why Browsing Feels Instant

GHDrive keeps a small local "table of contents" notebook (a local SQLite file) inside your device's state folder. When you run `ls`, `tree`, `find`, or `stat`, it reads that local notebook instead of asking GitHub every time.

When you run `ghdrive sync` (or add `--sync`), GHDrive downloads only the new tiny notes since your last visit and updates your notebook.

---

## 4. How Two Devices Never Overwrite Each Other

Instead of one giant shared file that two devices could fight over, **each device writes its own dated sticky notes** into `meta-vault` (an append-only list of small encrypted events).

```mermaid
flowchart TD
    L["Laptop writes note: added photos/a.jpg"] --> M["meta-vault (encrypted notes)"]
    P["Phone writes note: added docs/b.pdf"] --> M
    M --> S1["Laptop syncs -> sees both a.jpg and b.pdf"]
    M --> S2["Phone syncs -> sees both a.jpg and b.pdf"]
```

Because each device only appends its own notes (using its own `device_id`), both devices can work offline for days and merge cleanly when they reconnect.

---

## 5. Why Deleting Is a Two-Step Process (7-Day Wait)

When you run `ghdrive rm` (or `push --delete`), GHDrive does **not** immediately erase the encrypted blob from GitHub. Instead:

1. **Delete (`rm`):** writes a tiny *tombstone* note saying "this file is gone." You stop seeing it right away.
2. **Retire (`gc --execute`):** once nothing live needs a blob anymore, `gc` marks it *retired* and starts a **7-day waiting period** (grace period).
3. **Sweep (`gc --execute` later):** after the waiting period passes, `gc` finally deletes the blob from GitHub to free space.

That safety cushion ensures another offline device won't lose data or reference a blob that vanished mid-upload.

---

[← 04 — Features & Maintenance](04-features-and-maintenance.md) · Next: **[06 — Safety & Troubleshooting →](06-safety-and-fixes.md)**
