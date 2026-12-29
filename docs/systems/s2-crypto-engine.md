# S2 Architecture: Crypto Engine (`internal/crypto`)

> **Status:** v2 (Hardened & Locked)  
> **Depends on:** Go stdlib + `golang.org/x/crypto` (`argon2`, `chacha20poly1305`, `hkdf`) + `github.com/zeebo/blake3` (pure Go, CGO-free)  
> **Consumed by:** **S4** (Chunker & Packfiles), **S5** (Manifest & Local Index), **S7** (Transfer & Batch Engine)

---

## 0. Hardening Summary (v1 → v2)

1. **Per-Frame 4-Byte Length + Finality Header:** Every frame starts with a little-endian `uint32` `FrameHeader` (`bit 31 = isFinal`, `bits 0..30 = plainLen`), authenticated in `FrameAAD`. Eliminates streaming lookahead ambiguity and preserves exact `O(1)` HTTP `Range` stride (`4 + FrameSize + 16 = 4,194,324` bytes).
2. **`KeyEpoch` (`uint32`) Replaces Redundant `HeaderCRC`:** Immutable header fields are bound directly into `WrapAAD`, so tampering fails cryptographically before frame 0 is read. Those 4 bytes now store `KeyEpoch` (starting at `1`) for S9 key rotation without format migration.
3. **Explicit `KeyPurpose` Domain Separation:** `PurposeData` (`0x01`, `WrapKey`) vs `PurposeMeta` (`0x02`, `MetaKey`) is bound into both `WrapAAD` and `FrameAAD` so data-plane and control-plane blobs can never be confused.
4. **Locked `HKDF-SHA256` & Keyed `BLAKE3`:** `HKDF-SHA256` derives domain subkeys (`WrapKey`, `MetaKey`, `HashKey`, `IDKey`); keyed `BLAKE3-256` handles high-throughput deduplication IDs and `MetaContextID`.
5. **Anti-DoS `KDFParams` Bounds:** Enforces security floors (`t >= 2`, `m >= 32 MiB`, `p >= 1`) and anti-DoS ceilings (`t <= 16`, `m <= 1 GiB`, `p <= 16`) with non-zero 32-byte salt validation.
6. **Zero-Leak Pooled 4 MiB Frame Buffers:** Pointer-boxed `sync.Pool` avoids per-frame heap churn and zeroes plaintext buffers via `clear()` before returning them to the pool.
7. **Strict Unauthenticated-Data Barrier & `PlaintextLen` Enforcement:** `DecryptReader.Read(p)` never copies unverified bytes into `p`, enforces `totalPlain == Header.PlaintextLen` when known, and rejects trailing bytes after `isFinal == 1` (`ErrTrailingData`).
8. **Deferred Flush Rule:** `EncryptWriter` flushes a full frame as non-final only when subsequent bytes arrive, so exact multiples of `FrameSize` emit a single final full frame without an empty trailing frame.

---

## 1. Module Layout

```text
internal/crypto/
├── errors.go           # Sentinel errors (ErrAuthFailed, ErrInvalidHeader, ErrTruncated, ...)
├── kdf.go              # KDFParams (Argon2id), Validate(), GenerateSalt(), DeriveMasterKey()
├── keyring.go          # Multi-epoch Keyring (HKDF-SHA256 subkeys), KeyPurpose, Close()
├── hash.go             # Keyed BLAKE3-256 streaming hasher & MetaContextID
├── pool.go             # Pointer-boxed sync.Pool with clear() wiping on release
├── frame.go            # 112-byte Header, 4-byte FrameHeader, WrapAAD/FrameAAD, FrameRangeFor
├── envelope.go         # DEK generation, wrapDEK / unwrapDEK
├── stream.go           # EncryptWriter, DecryptReader, DecryptFrameAt
├── crypto_test.go      # Round-trip matrix, Range reads, concurrency, 64 MiB benchmark
└── regression_test.go  # Tamper matrix, reorder/splice, truncation, purpose isolation, epochs
```

---

## 2. Binary Wire Format (Version 1)

### Blob Header (`HeaderSize = 112` bytes, little-endian)

| Offset | Size | Field | Description |
|--------|------|-------|-------------|
| `0` | `4` | `Magic` | ASCII `"GHDR"` |
| `4` | `1` | `Version` | `0x01` |
| `5` | `1` | `SuiteID` | `0x01` (`XChaCha20-Poly1305` + `HKDF-SHA256` + `BLAKE3`) |
| `6` | `1` | `Flags` | Must be `0x00` in v1 |
| `7` | `1` | `Reserved` | Must be `0x00` |
| `8` | `4` | `FrameSize` | Default `4 MiB` (`4194304`), valid `64 KiB..16 MiB` |
| `12` | `24` | `WrapNonce` | Random `XChaCha20-Poly1305` nonce for `WrappedDEK` |
| `36` | `48` | `WrappedDEK` | 32-byte `DEK` + 16-byte Poly1305 tag |
| `84` | `16` | `NoncePrefix` | Random 16-byte prefix (combined with `uint64(frameIdx)` for 24-byte nonce) |
| `100` | `8` | `PlaintextLen` | Total plaintext length, or `0xFFFFFFFFFFFFFFFF` if unknown |
| `108` | `4` | `KeyEpoch` | `uint32` epoch (`>= 1`) |

### Per-Frame Layout

| Offset | Size | Field | Description |
|--------|------|-------|-------------|
| `0` | `4` | `FrameHeader` | `bit 31 = isFinal`, `bits 0..30 = plainLen` |
| `4` | `plainLen` | `Ciphertext` | Encrypted bytes (`plainLen == FrameSize` for non-final frames) |
| `4 + plainLen` | `16` | `Tag` | Poly1305 tag |

### Associated Data (AAD)
- **`WrapAAD`:** `"ghdrive/v1/dek-wrap" || Purpose (1B) || ContextID (32B) || Header[0:12] || Header[84:112]`
- **`FrameAAD`:** `Version (1B) || SuiteID (1B) || Purpose (1B) || ContextID (32B) || FrameIdx (8B LE) || FrameHdr (4B LE) || Header[0:112]`

### Sentinel Errors (`errors.go`)
`ErrInvalidHeader`, `ErrUnsupportedFlags`, `ErrUnknownEpoch`, `ErrAuthFailed`, `ErrTruncated`, `ErrTrailingData`, `ErrInvalidKDFParams`, `ErrInvalidKey`, `ErrInvalidSalt`, `ErrInvalidRange`.
