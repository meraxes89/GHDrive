# GHDrive S9 Architecture Spec — Hardening, CI & Release Engineering

> **Status:** Locked v2 (Implemented & Verified — no release tag created)
> **Scope:** `.github/workflows/`, `.github/dependabot.yml`, `test/`, `Makefile`, `README.md`, `SECURITY.md`, `LICENSE`
> **Dependencies:** Zero new runtime Go dependencies. Pure-Go `CGO_ENABLED=0` release artifacts across all platforms including Termux `android/arm64`.

> **Implementation Notes:**
> - `release.yml` uses valid glob `v[0-9]*.[0-9]*.[0-9]*` + strict bash SemVer regex, `needs: [validate-tag, verify, build]`, `prerelease` detection, deterministic `SOURCE_DATE_EPOCH` archives, `SHA256SUMS.txt` self-verification, and SHA-pinned actions with `permissions: {}`.
> - `ci.yml` runs `gofmt`, `go mod verify`, `go mod tidy -diff`, `go vet`, Linux `-race`, `CGO_ENABLED=0`, cross-OS (`windows-latest`, `macos-latest`), 6-target `cross-build`, `-tags=live` compile gate, and pinned `govulncheck@v1.1.4`.
> - `test/smoke/github_live_test.go` fails closed unless `GHDRIVE_LIVE_CONFIRM_DESTRUCTIVE=1` and the target repo has zero `meta-*`/`vol-*` volumes; cleans up under detached `context.Background()` timeout.
> - **No Git tag or GitHub Release was created.**

---

## 1. Purpose, Scope & Non-Goals

S1–S8 give GHDrive a complete, working, zero-knowledge CLI. S9 hardens it for real users and ongoing maintenance: automated race-checked CI, reproducible multi-platform releases, cross-subsystem integration tests, optional opt-in live GitHub smoke tests, and accurate documentation.

### In Scope (S9a — Ship Now)
- **GitHub Actions CI (`.github/workflows/ci.yml`):**
  - `gofmt -l .` formatting gate
  - `go vet ./...`
  - `CGO_ENABLED=1 go test -race -count=1 ./...` on Linux (catches races Termux `android/arm64` cannot run)
  - `CGO_ENABLED=0` cross-platform build matrix (`linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`, `android/arm64`)
  - Least-privilege `permissions: contents: read`
- **GitHub Actions Release (`.github/workflows/release.yml`):**
  - Triggered strictly on `v*.*.*` tags
  - Reproducible `CGO_ENABLED=0 -trimpath` builds with `-ldflags` injecting `buildVersion`, `buildCommit`, `buildDate`
  - Archives + `SHA256SUMS.txt` attached to the GitHub Release
- **Integration & Smoke Test Suite (`test/`):**
  - `test/integration/`: multi-device concurrent sync (`devA` + `devB`), offline outbox + GC divergence, compaction + two-phase GC end-to-end, compiled binary `os/exec` smoke test on `--local-store`
  - `test/smoke/`: build-tagged `//go:build live` GitHub Releases smoke test (explicitly opt-in via env vars; cleans up created releases via `t.Cleanup`)
- **Docs & Developer Ergonomics:**
  - Updated `Makefile` (`build`, `test`, `test-race`, `vet`, `cross`, `clean`)
  - Updated `README.md` (real quickstart, Termux notes, private-repo warning, command summary, exit codes)
  - `SECURITY.md` (zero-knowledge threat model, public-repo metadata leakage, secret hygiene, disclosure policy)

### Deferred to Phase 2 (Not Built in S9a)
- `FastCDC` variable-size chunking
- Interactive full-screen TUI (`ghdrive browse`)
- Local WebDAV / HTTP UI (`ghdrive serve`)
- Automated fuzzing harness corpus management beyond short regression fuzz targets

---

## 2. Planned File Layout

```text
.github/
  workflows/
    ci.yml            # Format, vet, race tests (Linux), CGO_ENABLED=0 cross-compile matrix
    release.yml       # Tag-triggered reproducible archives + SHA256SUMS.txt
test/
  integration/
    multidevice_test.go  # 2-device concurrent push/pull/conflict/compact/gc simulation
    cli_binary_test.go   # Builds real ghdrive binary & runs full CLI workflow via os/exec
  smoke/
    github_live_test.go  # //go:build live opt-in real GitHub Releases smoke test
Makefile                 # Updated Termux-safe + CI targets
README.md                # Real quickstart, architecture overview, exit codes
SECURITY.md              # Threat model & public-repo metadata disclosure
```

---

## 3. CI Pipeline (`.github/workflows/ci.yml`)

- **Triggers:** `push` to `main`, `pull_request` to `main`
- **Concurrency:** cancel superseded runs per branch/PR
- **Permissions:** `contents: read` (never exposes write tokens on PRs)
- **Jobs:**
  1. **`test` (`ubuntu-latest`, Go `1.26.x`):**
     - `test -z "$(gofmt -l .)"`
     - `go vet ./...`
     - `CGO_ENABLED=1 go test -race -count=1 ./...`
     - `CGO_ENABLED=0 go test -count=1 ./test/integration/...`
  2. **`cross-build` (`ubuntu-latest`, Go `1.26.x`):**
     - Matrix: `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`, `android/arm64`
     - `CGO_ENABLED=0 GOOS=${{ matrix.goos }} GOARCH=${{ matrix.goarch }} go build -trimpath ./cmd/ghdrive`
  3. **`vulncheck` (`ubuntu-latest`, advisory / pinned):**
     - `go run golang.org/x/vuln/cmd/govulncheck@latest ./...` (or pinned version — *see Open Question #2*)

---

## 4. Release Pipeline (`.github/workflows/release.yml`)

- **Triggers:** `push` tags matching `v[0-9]+.[0-9]+.[0-9]+*`
- **Permissions:** `contents: write` (strictly in tag-triggered release job)
- **Build flags:**
  ```sh
  CGO_ENABLED=0 GOOS=$GOOS GOARCH=$GOARCH go build \
    -trimpath \
    -ldflags "-s -w \
      -X github.com/meraxes89/GHDrive/internal/cli.buildVersion=$VERSION \
      -X github.com/meraxes89/GHDrive/internal/cli.buildCommit=$SHA \
      -X github.com/meraxes89/GHDrive/internal/cli.buildDate=$DATE" \
    -o "$OUT" ./cmd/ghdrive
  ```
- **Outputs:**
  - `ghdrive_<version>_<os>_<arch>.tar.gz` (`.zip` for Windows)
  - `SHA256SUMS.txt` generated deterministically (`sha256sum` sorted)
  - Published as a GitHub Release with `generate_release_notes: true`

---

## 5. Integration & Live Smoke Tests (`test/`)

### `test/integration/multidevice_test.go`
- Two independent devices (`devA`, `devB`) sharing a `LocalFSStore` (separate `StateDir`/`CacheDir`, same passphrase/vault):
  1. `devA` initializes vault, pushes mixed files (empty, packed, standalone, chunked).
  2. `devB` syncs and pulls, verifies byte-for-byte identity.
  3. Concurrent divergent writes: `devA` modifies `a.txt` and adds `onlyA.txt`; `devB` modifies `b.txt` and adds `onlyB.txt`.
  4. Both sync and converge to identical logical trees with zero lost updates.
  5. Compaction + two-phase GC end-to-end: delete `onlyA.txt`, compact, retire, advance clock past grace, sweep, verify `fsck` clean.

### `test/integration/cli_binary_test.go`
- Compiles the real `ghdrive` binary into `t.TempDir()` with `-ldflags` injecting a test version.
- Verifies `version --json` reflects injected metadata.
- Runs full CLI workflow (`init` → `push` → `ls` → `cat` → `pull` → `status` → `fsck --local-only` → `gc`) as real subprocesses asserting exit codes and pure stdout/stderr separation.

### `test/smoke/github_live_test.go` (`//go:build live`)
- Guarded behind `//go:build live` AND skips cleanly unless `GHDRIVE_LIVE_REPO`, `GHDRIVE_LIVE_TOKEN`, and `GHDRIVE_LIVE_KEY` are set.
- Uses a unique prefix/tag namespace and deletes every test release created during the run in `t.Cleanup`.
- Exercises `VerifyAccess` → `InitVault` → small `Push` → `Pull` → `GetRange` → `fsck --deep` against real GitHub Releases API + CDN.

---

## 6. Open Questions for Senior Engineer (DC)

1. **Action pinning in GitHub Actions:** Should `actions/checkout`, `actions/setup-go`, and `softprops/action-gh-release` be pinned to full commit SHAs or major tags (`@v4`/`@v5`)?
2. **`govulncheck` gate policy:** Should `govulncheck` fail CI on any reported vuln, or run with a pinned version as a separate non-blocking/scheduled weekly job?
3. **Android/Termux release artifact:** Confirm `GOOS=android GOARCH=arm64 CGO_ENABLED=0` works cleanly without the Android NDK (we already know Go 1.27 builds it natively on Termux; cross-compiling from `linux/amd64` with `CGO_ENABLED=0` should also work cleanly!).
4. **Live smoke test safety:** Should `test/smoke/github_live_test.go` refuse to run on a repo that already contains any `meta-*` or `vol-*` releases so an operator can never accidentally point it at a production vault?
5. **LICENSE & `SECURITY.md`:** Confirm MIT vs Apache-2.0 preference for the repo license (left TBD in `README.md`).

---

## 7. Verification Gate

- [ ] `gofmt -l .` returns empty
- [ ] `go vet ./...` passes
- [ ] `CGO_ENABLED=0 go test -count=1 ./...` passes (including `test/integration/...`)
- [ ] Cross-compile check succeeds for `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`, `android/arm64`
- [ ] Built binary reports injected `-ldflags` version/commit/date
- [ ] `README.md`, `SECURITY.md`, `Makefile`, and `docs/s9-hardening-release.md` accurate and consistent with S1–S8
