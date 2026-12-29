# 01 — Setup

This guide takes you from zero to your first real encrypted backup on GitHub. It supports **Linux**, **Windows**, and **Android (Termux)**.

> **Easiest way to set up:** Once installed, run **`ghdrive setup`** from any folder. It guides you step by step (local sandbox, new GitHub vault, or second device), checks your token and passphrase *before* saving anything, and writes a private `0600` config file (`~/.config/ghdrive/config.env` on Linux/Termux, `%APPDATA%\ghdrive\config.env` on Windows) so GHDrive works from every directory. The manual steps below are great if you prefer scripting or setting up `.env.local` yourself.

> **Haven't tried GHDrive locally yet?** You can run the 2-minute no-GitHub tryout in [README.md](README.md) first.

---

## Step 1: Install or Build GHDrive

GHDrive is a single standalone program — no databases, Docker, or extra runtimes needed.

If you download a prebuilt release archive, **verify its checksum** first (commands shown in each platform box below). If you have Go installed, you can also build from source cleanly with `CGO_ENABLED=0 go build -o bin/ghdrive ./cmd/ghdrive`.

### Linux

```sh
# Optional: verify a downloaded release archive
sha256sum -c SHA256SUMS.txt --ignore-missing

# Extract and run
tar -xzf ghdrive_*_linux_amd64.tar.gz
chmod +x ghdrive_*_linux_amd64/ghdrive
./ghdrive_*_linux_amd64/ghdrive version

# Tip: lock down your .env.local file later so other users on the machine can't read it
chmod 600 .env.local
```

> **Privacy tip:** `ghdrive doctor` warns if `.env.local` has overly open permissions on Linux. For extra safety, you can use `GHDRIVE_TOKEN_FILE` and `GHDRIVE_KEY_FILE` (or the interactive hidden passphrase prompt / `--key-stdin`) instead of storing secrets in plaintext or shell history.

### Windows

**PowerShell:**

```powershell
# Optional: verify a downloaded release zip
Get-FileHash -Algorithm SHA256 .\ghdrive_*_windows_amd64.zip
# Compare the printed hash against SHA256SUMS.txt

Expand-Archive .\ghdrive_*_windows_amd64.zip -DestinationPath .\ghdrive
.\ghdrive\ghdrive_*_windows_amd64\ghdrive.exe version
```

**Command Prompt (CMD):**

```bat
certutil -hashfile ghdrive_vX.Y.Z_windows_amd64.zip SHA256
```

> **Windows tips:**
> - Remote vault paths always use forward slashes `/` (for example, `photos/2026`), even on Windows.
> - Linux POSIX `chmod 600` warnings don't apply the same way on Windows.
> - If a Linux machine uploaded both `README.md` and `readme.md`, Windows can't save both in the same folder — GHDrive stops safely with exit code `3` instead of silently overwriting one.

### Android (Termux)

```sh
# 1. Give Termux access to shared storage (creates ~/storage/shared/...)
termux-setup-storage

# 2. Keep the ghdrive binary inside ~ (NOT /sdcard — Android blocks running programs there)
CGO_ENABLED=0 go build -o ~/ghdrive ./cmd/ghdrive
~/ghdrive version
```

> **Termux tips:**
> - **Don't clear Termux app data** (or delete `~/.local/state/ghdrive`) — that's where your local index and `device_id` live.
> - On shared/SD/exFAT storage, timestamps can drift slightly — add `--mtime-tolerance 2s` to `push`/`pull` so unchanged files don't keep re-uploading.
> - For long uploads on a phone, run `termux-wake-lock` before starting, and consider the low-memory profile: `--workers 2 --max-ram-buffer 4MiB`.
> - If you use a cross-compiled `android/arm64` binary and hit TLS/certificate errors, set `SSL_CERT_FILE="$PREFIX/etc/tls/cert.pem"` (or build natively inside Termux with `go build`).

---

## Step 2: Create a Private Empty GitHub Repository

1. Go to GitHub and click **New repository**.
2. Name it something boring (for example, `my-backup-vault`).
3. Choose **Private** *(strongly recommended — a public repo still leaks how many files/volumes you have, rough sizes, and when you upload)*.
4. Leave it **empty** (no README, no `.gitignore`, no license needed).
5. Click **Create repository**.

---

## Step 3: Create a Limited GitHub Token

You do **not** want to give GHDrive access to all your GitHub repos. Give it access to **only** this one backup repo:

1. Open GitHub → **Settings** → **Developer settings** → **Personal access tokens** → **Fine-grained tokens**.
2. Click **Generate new token**.
3. Give it a name (e.g., `ghdrive-laptop`) and pick an expiration date.
4. Under **Repository access**, choose **Only select repositories** → pick your empty backup repo.
5. Under **Repository permissions**, find **Contents** and set it to **Read and write**.
   *(GitHub automatically turns on **Metadata: Read-only** — that's normal and required.)*
6. Click **Generate token** and copy it right away (you won't be able to view it again).

> **Expiring tokens never lose data.** When your token expires later, just generate a new one and replace `GHDRIVE_TOKEN` in `.env.local`. All your files stay untouched.

---

## Step 4: Configure Your Secrets

Create a file named `.env.local` in your working folder (never commit it to Git!):

```sh
GHDRIVE_REPO=your-username/my-backup-vault
GHDRIVE_TOKEN=github_pat_replace_me
GHDRIVE_KEY=your-very-strong-passphrase
```

> **Two golden rules:**
> - **Don't set `GHDRIVE_DEVICE_ID` manually** unless you know why — GHDrive creates a unique random ID automatically per device. If you put your real name or hostname in it, remember that volume tag names are visible on GitHub.
> - **Don't have to store `GHDRIVE_KEY` in plaintext:** Leave `GHDRIVE_KEY` out of `.env.local` to get a hidden passphrase prompt when you run commands, or point `GHDRIVE_TOKEN_FILE` / `GHDRIVE_KEY_FILE` at protected files (or pass `--key-stdin` for scripts).

On Linux/Termux, lock permissions:

```sh
chmod 600 .env.local
```

---

## Step 5: Initialize the Vault & Run `doctor`

Run `init` **once** for a brand-new repository:

```sh
ghdrive init
```

You should see something like:

```text
Initialized vault in your-username/my-backup-vault (device: a1b2c3d4e5f60718)
```

Now run `doctor` to confirm your config, local database, and GitHub connection all look healthy:

```sh
ghdrive doctor
```

You'll see a short list of `ok` checks for config, state dir, SQLite index, and remote access. If anything is missing or permissions on `.env.local` are too wide, `doctor` tells you plainly what to fix.

---

## Step 6: Upload 1 Test File & Restore It

Always verify a round-trip once before trusting it with your big folders:

```sh
echo "it works" > hello.txt
ghdrive push hello.txt tests
ghdrive ls -r tests
ghdrive pull tests/hello.txt ./verify-restore
cat ./verify-restore/hello.txt
```

Clean up the test file when you're happy (`rm -rf ./verify-restore hello.txt` and `ghdrive rm tests/hello.txt`).

---

## Wait — What Are Those Weird Releases on GitHub?

If you open your repo's **Releases** tab on GitHub, you'll see tags like:

- `meta-vault` (your encrypted table of contents & history)
- `vol-a1b2c3d4e5f60718-00001` (your encrypted data blobs)

**This is completely normal.** Never manually rename, edit, or delete Releases or assets in the GitHub browser — always use GHDrive commands (`rm`, `compact`, `gc`) instead.

---

[← Start Here](README.md) · Next: **[02 — Everyday Use →](02-everyday-use.md)**
