# GHDrive S8 Architecture Spec — CLI Surface (`internal/cli`, `cmd/ghdrive`)

> **Status:** Locked v2 (Implemented & Verified)
> **Packages:** `internal/cli`, `cmd/ghdrive`
> **Dependencies:** S1–S7 + `github.com/spf13/cobra` + `golang.org/x/term` (pure-Go, CGO-free, Termux `android/arm64` compatible).

> **Implementation Notes:**
> - All command handlers using `App` execute through `runWithApp` with unconditional `defer app.Close()` (never `PersistentPostRunE`).
> - `--local-store <dir>` isolates SQLite state deterministically via `local-<sha256(absPath)[:6]>`.
> - `vault_id` pinning (`ErrVaultMismatch`) guards against mixing local `index.db` across vaults.
> - `gc` and `repair` are dry-run by default and require explicit `--execute` (decoupled from `--yes`).
> - Browse commands (`ls`, `tree`, `find`, `stat`, `status`) are local-cache-first with explicit `--sync`.
> - `pull` requires exact 2 args (`<remote-prefix> <local-dir>`); `cat` rejects `--json` and handles `EPIPE` silently.
> - Verification on Termux `android/arm64`: `CGO_ENABLED=0 go test -count=1 ./...`, `go vet ./...`, `CGO_ENABLED=0 go build -o bin/ghdrive ./cmd/ghdrive`.

---

## 1. Purpose, Scope & Non-Goals

S8 is the thin, ergonomic `rclone`-inspired CLI layer wrapping S1–S7. It must contain **no storage, crypto, manifest, or transfer logic** — only flag parsing, runtime wiring, signal handling, human/JSON formatting, and deterministic exit codes.

### In Scope
- Cobra root command and subcommands:
  - **Setup & Sync:** `init`, `sync`, `compact`, `version`
  - **Transfers:** `push`, `pull`
  - **Offline-capable Browse/Inspect:** `ls`, `tree`, `find`, `stat`, `cat`, `status`
  - **Mutations:** `rm`, `mv`
  - **Maintenance:** `fsck`, `repair`, `gc`
- Clean `stdout` vs `stderr` separation (data & `--json` on `stdout`; progress, warnings, prompts, errors on `stderr`).
- Two-stage `SIGINT`/`SIGTERM` cancellation wired directly to S7's `ShutdownCtx`.
- Secure credential handling (never accept tokens/keys as positional/flag strings; use env, `*_FILE`, stdin, or hidden TTY prompt).
- `--local-store <dir>` flag so the full CLI runs offline against `LocalFSStore` for testing and local backups.

### Non-Goals
- Interactive full-screen TUI (`browse`), WebDAV/HTTP server (`serve`), or shell daemon (Phase 2 / S9).
- Auto-updater or telemetry.
- Re-implementing retry, chunking, encryption, or GC logic inside Cobra handlers.

---

## 2. Package Layout

```text
cmd/ghdrive/
  main.go          # Tiny entrypoint: calls cli.Execute(os.Args[1:], streams) + os.Exit(code)
internal/cli/
  root.go          # Root cobra.Command, global flags, persistent PreRun/PostRun, exit code mapping
  app.go           # Runtime builder: Config -> Secret -> Keyring/Vault -> Store -> Index -> Manager -> Alloc -> Engine
  exitcodes.go     # Deterministic exit code constants & error-to-exit-code classifier
  signals.go       # Two-stage SIGINT/SIGTERM context helper (grace ctx + hard abort ctx)
  output.go        # Human table/tree/size formatters, JSON/NDJSON encoder, throttled stderr progress renderer
  prompt.go        # Hidden passphrase/confirmation prompt (no echo on TTY; stdin pipe fallback)
  cmd_init.go      # `ghdrive init`
  cmd_transfer.go  # `ghdrive push`, `ghdrive pull`
  cmd_sync.go      # `ghdrive sync`, `ghdrive compact`
  cmd_browse.go    # `ghdrive ls`, `ghdrive tree`, `ghdrive find`, `ghdrive stat`, `ghdrive cat`, `ghdrive status`
  cmd_mutate.go    # `ghdrive rm`, `ghdrive mv`
  cmd_maint.go     # `ghdrive fsck`, `ghdrive repair`, `ghdrive gc`
  cmd_version.go   # `ghdrive version`
  cli_test.go      # End-to-end Cobra command tests on LocalFSStore (stdout/stderr capture, exit codes)
```

---

## 3. Global Flags & Configuration Precedence

Precedence follows S1: **CLI flags > environment variables > `.env.local` > defaults**.

| Flag | Short | Description |
|------|-------|-------------|
| `--env <path>` | | Path to `.env.local` (default: S1 auto-discovery) |
| `--repo <owner/name>` | | Override `GHDRIVE_REPO` |
| `--api-url <url>` | | Override GitHub API base URL (GHES support) |
| `--state-dir <dir>` | | Override S1 `StateDir` |
| `--cache-dir <dir>` | | Override S1 `CacheDir` |
| `--local-store <dir>` | | Use `storage.LocalFSStore` instead of GitHub Releases (offline/CI) |
| `--json` | | Emit machine-readable JSON / NDJSON to `stdout` (disables ANSI & human tables) |
| `--quiet` | `-q` | Suppress progress and non-error info on `stderr` |
| `--verbose` | `-v` | Include extra diagnostic detail on `stderr` |
| `--no-sync` | | Skip remote `SyncPull` before read/browse commands (use local SQLite cache only) |
| `--dry-run` | `-n` | Preview side effects (`push`, `pull`, `rm`, `gc`, `compact`) |
| `--yes` | `-y` | Skip interactive confirmation prompts for destructive operations |

### Credential & Passphrase Security Rules
1. **Never** expose `--token` or `--key` flags (avoids leaking secrets in shell history and `/proc/<pid>/cmdline`).
2. Load `GHDRIVE_TOKEN` / `GHDRIVE_KEY` strictly via S1 (`env`, `*_FILE`, or `.env.local`).
3. If `GHDRIVE_KEY` is unset:
   - On TTY: prompt without echo (`golang.org/x/term.ReadPassword`); on `init`, prompt twice to confirm.
   - Non-TTY with no key source: fail immediately with exit code `2` (usage/config error) rather than hanging.
4. `ghdrive ls/tree/find/stat/status` with `--no-sync` (and no remote access) can open the local SQLite index **without** requiring `GHDRIVE_TOKEN`.

---

## 4. Command Reference

### 4.1 Vault & Sync
- **`ghdrive init`**
  - Connects to `BlobStore`, verifies access (`VerifyAccess`), checks vault doesn't already exist, derives Argon2id master key from passphrase (confirmed twice on TTY or supplied via `GHDRIVE_KEY`), creates `meta-vault/vault.json` + `keycheck.enc`, initializes local `StateDir/index.db`.
  - Prints vault ID, chunk algo, and a concise note recommending a **private** repository.
- **`ghdrive sync [--recover-outbox]`**
  - Runs S7's outbox-guarded `SyncPull` → outbox check → `FlushOutbox`.
  - Reports snapshots merged, events applied/pushed, quarantined count, tree conflicts, and warnings.
- **`ghdrive compact [--purge-before <RFC3339>] [--dry-run]`**
  - Requires empty outbox (runs `sync` first unless `--no-sync`).
  - Writes a new immutable snapshot to `meta-snap-NNNNN` via `manifest.Manager.Compact`.
  - Tombstones are kept indefinitely unless `--purge-before` is explicitly passed.
- **`ghdrive version`**
  - Prints version, commit, build date, Go version, and `GOOS/GOARCH` (JSON object with `--json`).

### 4.2 Transfers
- **`ghdrive push <local-path> [remote-prefix]`**
  - Flags: `--dry-run`, `--delete`, `--delete-excluded`, `--max-delete <N>`, `--allow-empty-root-delete`, `--allow-delete-on-scan-error`, `--include <glob>` (repeatable), `--exclude <glob>` (repeatable), `--no-ignore`, `--checksum`, `--size-only`, `--mtime-tolerance <dur>`, `--verify-dedup`, `--create-empty-dirs`, `--recover-outbox`, `--workers <N>`, `--commit-every-blobs <N>`, `--commit-every-time <dur>`.
  - Streams throttled progress updates to `stderr` (or NDJSON `ProgressEvent` lines to `stdout` when `--json` is set; final summary event has `"phase":"done"`).
- **`ghdrive pull [remote-prefix] <local-dir>`**
  - Flags: `--dry-run`, `--include <glob>`, `--exclude <glob>`, `--checksum`, `--size-only`, `--mtime-tolerance <dur>`, `--no-overwrite`, `--workers <N>`, `--coalesce-ratio <float>`, `--coalesce-min <N>`, `--range-merge-gap <size>`.
  - Default `remote-prefix` is `""` (vault root) when only `<local-dir>` is provided? *Or require both explicitly to avoid footguns — see Open Question #2.*

### 4.3 Browse & Inspect (Offline-Capable)
- **`ghdrive ls [remote-prefix] [-l|--long] [-r|--recursive]`**
  - Lists entries from S5 `Index`. Syncs first unless `--no-sync`.
  - Human output: clean names (dirs with trailing `/`), or `-l` with size, mtime, kind.
- **`ghdrive tree [remote-prefix] [--depth <N>]`**
  - ASCII tree view of live entries from S5 `Index`.
- **`ghdrive find <pattern> [--path <prefix>]`**
  - Case-insensitive substring/glob search via S5 `Index`.
- **`ghdrive stat <remote-path>`**
  - Shows logical path, kind, size, mode, mtime, keyed `content_hash`, chunk algo, `HLC`, `device_id`, and blob ref count + replica tags/GC states.
- **`ghdrive cat <remote-path>`**
  - Streams decrypted verified bytes directly to `stdout` via `Engine.StreamFile`. Refuses directories/tombstones. Never writes progress spam to `stdout`.
- **`ghdrive status`**
  - Calls S6 `volume.ComputeStatus`. Displays logical bytes, unique physical bytes, dedup ratio, live/retiring/deleted blob counts, pending outbox events, quarantined events, tree conflicts, and active volume info.

### 4.4 Mutations
- **`ghdrive rm <remote-path> [-r|--recursive] [--dry-run] [--yes]`**
  - Emits `OpDelete` tombstones via `manifest.Manager.CommitBatch`.
  - Refuses deleting a non-empty directory without `-r`.
  - Prompts for confirmation on `-r` unless `--yes` or `--dry-run`.
- **`ghdrive mv <old-path> <new-path>`**
  - Emits `OpMove` via `manifest.Manager.CommitBatch` (zero data re-upload!).
  - Validates destination path and refuses moving a directory into its own subtree.

### 4.5 Maintenance
- **`ghdrive fsck [--deep]`**
  - Runs S6 `volume.RunAudit` (fast structural audit by default; `--deep` downloads & verifies S2 decrypt + keyed `BLAKE3` + `GHPK` footer).
  - Exits non-zero (`4`) if any integrity error is found.
- **`ghdrive repair [--dry-run]`**
  - Runs S6 `volume.RepairMissingLocations` (explicitly opt-in; reports healed/unresolved locations).
- **`ghdrive gc [--dry-run] [--sweep] [--prune-duplicates] [--grace <dur>] [--yes]`**
  - **Dry-run by default** (mirrors S6 safety invariant!).
  - To actually execute Phase 1 (`retire`) or Phase 2 (`sweep`), requires explicit `--apply` (or `--yes`) — *see Open Question #3*.

---

## 5. `stdout` / `stderr` & `--json` Output Contract

- **Human mode (default):**
  - `stdout`: command payload (`ls` rows, `tree`, `cat` raw bytes, `stat`, `status` summary).
  - `stderr`: throttled progress bar/lines, warnings, prompts, structured error messages.
- **JSON mode (`--json`):**
  - `stdout`: single valid JSON object for discrete commands (`init`, `sync`, `compact`, `stat`, `status`, `fsck`, `repair`, `gc`, `version`), OR newline-delimited JSON (**NDJSON**) for streaming commands (`ls`, `find`, `push`, `pull`).
  - `stderr`: errors only (or JSON error object on exit? *see Open Question #4*).
  - Raw binary `cat` ignores `--json` or errors with exit code `2` so binary bytes are never corrupted.

---

## 6. Two-Stage Signal Handling & Exit Codes

### Signals (`signals.go`)
- **First `SIGINT` / `SIGTERM`:** cancels primary `ctx`. S7 stops dispatching new files/blobs, releases S6 `Slot`s, closes temp buffers, and flushes already-uploaded blobs under `ShutdownTimeout` (`15s`). Prints `interrupted — finishing in-flight commits (press Ctrl+C again to abort)...` to `stderr`.
- **Second `SIGINT` / `SIGTERM`:** cancels `ShutdownCtx`, immediately aborting grace flush and exiting `130`.

### Deterministic Exit Codes (`exitcodes.go`)
| Code | Meaning | Trigger Examples |
|------|---------|------------------|
| `0` | Success | Clean completion (including `--dry-run` with no blocked safety gates) |
| `1` | Runtime / partial failure | Network error, `TransferResult.Errors` non-empty, backend 5xx |
| `2` | Usage / config / auth error | Invalid flags, missing `GHDRIVE_REPO`, missing key on non-TTY, bad passphrase, `ErrNotAFile` |
| `3` | Conflict / safety gate blocked | `ErrDeleteAborted`, `ErrOutboxBlobRetired`, `ErrTreeConflict`, `ErrCaseCollision`, `ErrSymlinkEscape` |
| `4` | Integrity / verification failure | `ErrCorruptData`, `ErrBlobSizeMismatch`, `fsck` found errors |
| `5` | Not found | `ls`/`stat`/`cat`/`rm`/`mv` target missing |
| `130` | Interrupted | `SIGINT` / `SIGTERM` |

---

## 7. Open Questions for Senior Engineer (DC)

1. **`ghdrive gc` UX safety:** Should `gc` be **dry-run by default** and require `--apply` to mutate (with `--yes` skipping the confirmation prompt), or is `--dry-run=false` expected when a user passes `--sweep`?
2. **`ghdrive pull` argument shape:** Should `pull` take `ghdrive pull <remote-prefix> <local-dir>` (explicit, `rclone`-style; use `""` or `.` for root) or allow single-arg `ghdrive pull <local-dir>`?
3. **Read-only browse commands (`ls`, `tree`, `find`, `stat`, `cat`) sync default:** Should browse commands **auto-sync** by default (safe multi-device freshness, needs token/network) or be **local-cache-first** with `--sync` flag (instant offline UX on Termux)?
4. **Error format under `--json`:** Should fatal errors print a JSON object `{"error":"...","code":N}` to `stderr` (or `stdout`) when `--json` is set, so wrapper scripts can parse errors reliably?
5. **CLI `FilterRule` order (`--include` / `--exclude`):** Cobra string slices split `--include` and `--exclude` into two separate slices, losing their interleaved CLI order! Should we add a custom `pflag.Value` that preserves exact order across repeated `--include`/`--exclude` flags (just like `rclone`)?
6. **Direct vs indirect `cmd/ghdrive` wiring:** Confirm `version` metadata injected via `-ldflags "-X ..."` at build time, plus `ghdrive completion` left as Cobra's built-in default (bash/zsh/fish).
7. **`ghdrive status` & `fsck` passphrase requirement:** Opening `meta-vault` and decrypting events requires `GHDRIVE_KEY`. Confirm `status` with `--no-sync` can inspect local SQLite `index.db` **without** requiring `GHDRIVE_KEY` (only `meta-*` sync and `fsck --deep` need the key).

---

## 8. Planned Verification Suite (`internal/cli/cli_test.go`)

1. **Full CLI workflow on `--local-store`:** `init` → `push` → `ls` / `tree` / `find` / `stat` / `cat` / `status` → `mv` → `rm` → `pull` → `compact` → `fsck` → `gc --dry-run`.
2. **Stream hygiene:** Verify `ghdrive cat` produces exact raw bytes on `stdout` with zero banners/logs mixed in, and `--json` commands produce valid JSON/NDJSON on `stdout`.
3. **Exit-code contract:** Assert exact exit codes for missing config (`2`), missing target (`5`), `fsck` corruption (`4`), `DeleteRemote` empty-root block (`3`), and partial failure (`1`).
4. **Ordered filter flags:** Verify `--include 'keep/**' --exclude '*.tmp'` preserves exact rule ordering (not grouped by flag name).
5. **No-secret-leak test:** Ensure `--help` exposes no `--token`/`--key` flags and error output never prints secret values.
6. **Offline local-index test:** `ls --no-sync` and `status --no-sync` succeed with zero `GHDRIVE_TOKEN` / `GHDRIVE_KEY`.
7. **Termux verification:** `CGO_ENABLED=0 go test -count=1 ./...`, `go vet ./...`, and `CGO_ENABLED=0 go build -o bin/ghdrive ./cmd/ghdrive`.
