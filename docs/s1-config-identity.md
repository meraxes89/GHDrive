# S1 Architecture: Config & Identity (`internal/config`)

> **Status:** v2 (Hardened & Locked)  
> **Depends on:** Go standard library only (`crypto/rand`, `log/slog`, `net/url`, `os`, `path/filepath`, `regexp`, `runtime`, `strconv`, `strings`, `sync`, etc.)  
> **Consumed by:** All higher subsystems (`S2`–`S8`)

---

## 0. Hardening Summary (v1 → v2)

1. **State vs. Cache Separation:** Split durable `StateDir` (local identity, SQLite index metadata) from ephemeral `CacheDir` (frame cache, staged uploads) so clearing `~/.cache` never silently mints a new `device_id`.
2. **Secret Type Safety:** Wrapped `Token` and `Key` in a `Secret` type with unexported value implementing `fmt.Stringer`, `fmt.GoStringer`, `slog.LogValuer`, and `json.Marshaler` (plus `json:"-"` tags on `Config`).
3. **Value Snapshot `Config`:** `Load()` returns `Config` by value so callers cannot mutate another subsystem's configuration mid-run.
4. **Atomic & Race-Free `device_id` Creation:** Uses fast-path read, then serializes creators via an in-process mutex + OS advisory lock (`syscall.Flock` on Unix; Android SELinux blocks `os.Link` hard links), double-checks `device_id`, writes + `fsync`s to a temp file in `StateDir`, atomically `os.Rename`s into place, and calls `syncDir` (build-tagged no-op on Windows). Readers never observe an empty or half-written file.
5. **Per-Repo Directories:** Defaults `device_id` to machine-global `<StateDir>/device_id`, and exposes `RepoStateDir()` / `RepoCacheDir()` (`<dir>/repos/<owner>__<repo>`) so S5/S6/S7 never collide across repos.
6. **Transport Security on API Bases:** Enforces `https://` on `GitHubAPIBase` and `GitHubUploadBase` unless host is loopback (`localhost`, `127.0.0.1`, `::1`) or `LoadOptions.AllowInsecureHTTP` is explicitly set.
7. **Human-Readable Byte Sizes & Frame Alignment:** `GHDRIVE_CHUNK_SIZE` accepts units (`64MiB`, `64M`, `100KB`, raw bytes) and enforces `4 MiB..1 GiB` divisible by S2's `4 MiB` frame size.
8. **Hardened `.env` & `*_FILE` Secret Loading:** Added `GHDRIVE_TOKEN_FILE` and `GHDRIVE_KEY_FILE` (preserving intentional passphrase spaces by trimming only trailing `\r\n`), strict POSIX key names, duplicate-key rejection, `ErrAmbiguousSecret` on same-level conflicts, and Unix `0o077` permission checks.
9. **Upgraded `.ghdriveignore` Matcher:** Added `**` (globstar with memoized DP), `!` (negation, last match wins), leading `/` anchoring, escaping (`\#`, `\!`, `\ `), and `ErrInvalidIgnorePattern` on malformed globs.

---

## 1. Purpose & Scope

S1 turns local environment inputs into a **validated runtime configuration snapshot**, a **race-free persistent device identity**, and a **deterministic ignore matcher** before any crypto, storage, or manifest operations execute.

### In Scope
- Strict zero-dependency `.env.local` parser with permission checks
- Precedence resolution across `LoadOptions`, process env, env file, secret files, and defaults
- Strongly typed `Secret` wrapper preventing accidental leakage via `fmt`, `slog`, or JSON
- Repository coordinate parsing, URL scheme hardening, and unit/range bounds validation
- Durable `StateDir` vs. ephemeral `CacheDir` resolution (XDG-compliant with OS fallbacks)
- Atomic, race-free `device_id` generation and persistence
- `.gitignore`-compatible `.ghdriveignore` matcher

### Out of Scope
- Key derivation / cryptographic validation of `GHDRIVE_KEY` (**S2: Crypto Engine**)
- GitHub API token validity/scope checks (**S3: Storage Backends**)
- Local SQLite database lifecycle (**S5: Manifest & Local Index**)
- CLI flag parsing / interactive prompts / OS keyring lookups (**S8: CLI Surface**, which feeds `LoadOptions`)

---

## 2. Module Layout

```text
internal/config/
├── config.go             # Config, LoadOptions, Load(), Validate(), RepoStateDir()/RepoCacheDir()
├── secret.go             # Secret wrapper + *_FILE loader + Unix perm check
├── device_id.go          # Atomic temp-file + fsync + os.Link device_id lifecycle
├── sync_dir_unix.go      # Directory fsync (!windows)
├── sync_dir_windows.go   # Directory fsync no-op (windows)
├── dotenv.go             # Strict .env parser (POSIX key names, dup rejection, perm check)
├── size.go               # Human-readable byte size parser
├── ignore.go             # .ghdriveignore matcher (**, !, /, trailing /, escaping)
├── errors.go             # Sentinel errors for S8 CLI exit codes
└── config_test.go        # Unit & concurrency tests
```

---

## 3. Configuration Precedence

Highest to lowest:
1. **Explicit `LoadOptions` fields** (CLI flags / programmatic callers / S8 keyring injection)
2. **Process environment variables** (`os.LookupEnv`, trimmed non-empty; `*_FILE` resolved when direct env var is absent)
3. **Env file** (default `.env.local`, silently skipped if missing; explicit `LoadOptions.EnvFile` returns `ErrEnvFileNotFound` if missing)
4. **Hardcoded defaults**

For `Token` and `Key`, setting both the direct variable and its `*_FILE` variant at the **same** precedence level returns `ErrAmbiguousSecret`. A higher-precedence source cleanly overrides a lower-precedence source.

---

## 4. Configuration Schema

| Field | Type | Env Var(s) | Default | Validation / Constraints |
|-------|------|------------|---------|--------------------------|
| `Repo` | `string` | `GHDRIVE_REPO` | *(required)* | Exact `owner/repo`; parts match `^[A-Za-z0-9._-]+$`, not `.` or `..` |
| `Owner` / `RepoName` | `string` | *(derived)* | — | Split from `Repo` |
| `Token` | `Secret` | `GHDRIVE_TOKEN` / `GHDRIVE_TOKEN_FILE` | *(required)* | Non-empty after trim; no `\r`/`\n`; `json:"-"` |
| `Key` | `Secret` | `GHDRIVE_KEY` / `GHDRIVE_KEY_FILE` | *(required)* | `strings.TrimSpace(val) != ""` (stored value preserved verbatim); `json:"-"` |
| `DeviceID` | `string` | `GHDRIVE_DEVICE_ID` | *(auto-generated)* | Matches `^[a-z0-9][a-z0-9-]{3,31}$` |
| `StateDir` | `string` | `GHDRIVE_STATE_DIR` | `$XDG_STATE_HOME/ghdrive` (fallback `~/.local/state/ghdrive` on Unix; `%LOCALAPPDATA%\ghdrive\state` on Windows) | Expanded for `~/`, cleaned, created `0700` on write |
| `CacheDir` | `string` | `GHDRIVE_CACHE_DIR` | `<UserCacheDir>/ghdrive` (fallback `~/.cache/ghdrive`) | Expanded for `~/`, cleaned |
| `Transfers` | `int` | `GHDRIVE_TRANSFERS` | `4` | `1..64` |
| `ChunkSize` | `int64` | `GHDRIVE_CHUNK_SIZE` | `64 MiB` (`67108864`) | Human units or bytes; `4 MiB..1 GiB`; divisible by `4 MiB` |
| `VolumeMaxAssets` | `int` | `GHDRIVE_VOLUME_MAX_ASSETS` | `950` | `1..999` |
| `GitHubAPIBase` | `string` | `GHDRIVE_API_BASE` | `https://api.github.com` | Valid URL, trailing `/` stripped; `https://` unless loopback |
| `GitHubUploadBase` | `string` | `GHDRIVE_UPLOAD_BASE` | `https://uploads.github.com` | Same URL rules |
| `AllowInsecureHTTP` | `bool` | *(LoadOptions only)* | `false` | Permits non-loopback `http://` for dev/tests |

---

## 5. Sentinel Errors (`errors.go`)

- `ErrEnvFileNotFound`
- `ErrMissingRequired`
- `ErrInvalidRepo`
- `ErrInvalidDeviceID`
- `ErrInvalidURL`
- `ErrInvalidSize`
- `ErrInvalidRange`
- `ErrAmbiguousSecret`
- `ErrInsecurePermissions`
- `ErrInvalidIgnorePattern`
