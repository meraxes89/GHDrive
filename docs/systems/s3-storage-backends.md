# S3 Architecture: Storage Backends (`internal/storage`)

> **Status:** Locked v2 (Implemented & Verified)  
> **Depends on:** Go stdlib only + **S1** (`internal/config`)  
> **Consumed by:** **S5** (Manifest & Local Index), **S6** (Volume Manager & GC), **S7** (Transfer & Batch Engine), **S8** (`init`/`doctor` via `VerifyAccess`)

---

## 0. Hardening Summary (v1 → Locked v2)

1. **Zombie `state: "starter"` Self-Healing:** `List`/`Head` hide uncommitted `starter` assets. Inside `Put`, on `422 already_exists`, raw release assets are inspected: our own or stale (`> StarterZombieTTL`, default `15m`) zombies are deleted and retried; fresh foreign zombies return `ErrUploadInProgress`; committed assets matching `opts.Size` on retry recover idempotently.
2. **Strict `GetRange` Alignment Verification:** Rejects `200 OK` when `start > 0` or `Content-Length > end-start+1`, and strictly verifies `Content-Range: bytes <s2>-<e2>/<total>` (`s2 == start && e2 <= end`).
3. **Two-Phase Control Plane / Data Plane Downloads:**
   - Phase 1 (`apiClient`, `CheckRedirect: ErrUseLastResponse`, `30s` context timeout, shared AIMD `Pacer`, `Bearer` token) resolves the `302` signed CDN URL.
   - Phase 2 (`cdnClient`, **zero** auth headers, no API pacer, `IdleTimeoutReader` `60s` stall limit) fetches bytes directly from CDN.
   - Short-lived signed URLs are cached (`se=`/`exp=` minus `15s` skew, clamped `[5s, 45s]`) with 1-shot evict & re-resolve on `401`/`403`/`404`/`410`.
4. **Shared AIMD `Pacer` with Single-Canary Wake-Up:** Global cooldown gate (`Retry-After` / `X-RateLimit-Reset`), single canary probe after cooldown expires, monotonic primary quota tracking with smooth cruise pacing below `100`, minimum write spacing (`150ms`), and deterministic `403` secondary-rate-limit vs auth classifier.
5. **Atomic `LocalFSStore.Put`:** Temp file → `fsync` → `os.Link(tmp, dst)` (with mutex-guarded `os.Rename` fallback on filesystems/SELinux policies such as Android/Termux that return `EACCES`/`EPERM`/`ENOSYS`/`EXDEV`).
6. **Strict ASCII Naming & Safe Pagination:** `ValidateVolumeTag`/`ValidateAssetName` prevent GitHub punctuation mangling and path traversal; `Put` asserts `resp.Name == requestedName`. `Link: rel="next"` validates exact `APIBase` origin match, enforces page caps (`20` assets / `1000` releases), and dedups by numeric `ID`.
7. **`singleflight` Bounded LRU Cache & `DeleteVolume`:** Coalesces cold-cache `List`/`EnsureVolume` stampedes; `DeleteVolume` enforces `ErrVolumeNotEmpty` and best-effort removes `refs/tags/<tag>`.
8. **`VerifyAccess` & `Stats()`:** Read-only credential/repo/push-permission verification (`GET /repos/{owner}/{repo}`) and atomic telemetry snapshots.

---

## 1. Module Layout

```text
internal/storage/
├── errors.go               # Sentinel errors + AlreadyExistsError, StatusError
├── store.go                # BlobStore interface, Capabilities, VolumeInfo, AssetInfo, RangeInfo, Stats
├── idle_reader.go          # Sliding idle/stall timeout io.ReadCloser + atomic byte counter
├── localfs.go              # Offline LocalFSStore (parity limits, atomic Put, Range reads)
├── localfs_sync_unix.go    # Directory fsync (!windows)
├── localfs_sync_windows.go # Directory fsync no-op (windows)
├── pacer.go                # Shared AIMD pacer, canary wake-up, Retry-After, 403 classifier
├── cache.go                # Bounded LRU metadata + signed-URL cache + stdlib singleflight
├── github.go               # GitHubReleaseStore (2-phase downloads, zombie-safe Put, VerifyAccess)
├── conformance_test.go     # Shared BlobStore contract suite (LocalFS + httptest GitHub)
├── pacer_test.go           # Fake-clock AIMD, canary wake-up, Retry-After, 403 tests
├── cache_test.go           # LRU eviction, signed URL TTL, singleflight coalescing tests
└── github_test.go          # Adversarial httptest suite (zombies, 302 auth strip, 200-on-Range, SSRF)
```

---

## 2. Sentinel Errors (`errors.go`)
`ErrNotFound`, `ErrAlreadyExists` (`*AlreadyExistsError{Existing AssetInfo}`), `ErrUploadInProgress`, `ErrVolumeNotEmpty`, `ErrVolumeFull`, `ErrAssetTooLarge`, `ErrRangeNotSatisfiable`, `ErrRangeNotSupported`, `ErrRateLimited`, `ErrUnauthorized`, `ErrInvalidName`, `ErrInvalidInput`.
