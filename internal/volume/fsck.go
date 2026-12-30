package volume

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"strings"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
	"github.com/zeebo/blake3"
)

// FindingSeverity classifies fsck finding severity.
type FindingSeverity string

const (
	SeverityCritical FindingSeverity = "critical"
	SeverityWarning  FindingSeverity = "warning"
	SeverityInfo     FindingSeverity = "info"
)

// AuditFinding describes a single integrity check finding.
type AuditFinding struct {
	Code      string
	Severity  FindingSeverity
	VolumeTag string
	AssetName string
	Path      string
	Detail    string
}

// AuditReport summarizes a read-only fsck run.
type AuditReport struct {
	Findings      []AuditFinding
	BlobsChecked  int
	BytesVerified int64
}

// HasCritical reports whether any critical finding was recorded.
func (r AuditReport) HasCritical() bool {
	for _, f := range r.Findings {
		if f.Severity == SeverityCritical {
			return true
		}
	}
	return false
}

// AuditOptions configures RunAudit.
type AuditOptions struct {
	Deep       bool
	VolumeTag  string
	PathPrefix string
	SamplePct  int // 0 or 100 checks all; 1..99 samples deterministically
	MaxBytes   int64
	Seed       int64
}

// RunAudit executes a strictly read-only metadata audit (and optional deep
// streaming S2/S4 verification).
func RunAudit(ctx context.Context, mgr *manifest.Manager, opts AuditOptions) (AuditReport, error) {
	var rep AuditReport

	// 1. Verify meta-vault exists (presence check).
	if _, err := mgr.Store.Head(ctx, manifest.VaultTag, manifest.VaultFile); err != nil {
		rep.Findings = append(rep.Findings, AuditFinding{
			Code:      "meta_vault_invalid",
			Severity:  SeverityCritical,
			VolumeTag: manifest.VaultTag,
			AssetName: manifest.VaultFile,
			Detail:    err.Error(),
		})
	}
	if _, err := mgr.Store.Head(ctx, manifest.VaultTag, manifest.KeyCheckFile); err != nil {
		rep.Findings = append(rep.Findings, AuditFinding{
			Code:      "meta_vault_invalid",
			Severity:  SeverityCritical,
			VolumeTag: manifest.VaultTag,
			AssetName: manifest.KeyCheckFile,
			Detail:    err.Error(),
		})
	}

	// 2. Quarantined events & tree conflicts.
	if qs, err := mgr.Index.Quarantine().List(); err == nil {
		for _, q := range qs {
			rep.Findings = append(rep.Findings, AuditFinding{
				Code:      "quarantined_event",
				Severity:  SeverityWarning,
				VolumeTag: q.ReleaseTag,
				AssetName: q.AssetName,
				Detail:    q.Reason + ": " + q.Detail,
			})
		}
	}
	if conflicts, err := mgr.Index.Entries().ValidateTreeConflicts(); err == nil {
		for _, c := range conflicts {
			rep.Findings = append(rep.Findings, AuditFinding{
				Code:     "tree_conflict",
				Severity: SeverityCritical,
				Path:     c.FilePath,
				Detail:   "file conflicts with descendant " + c.DescendantPath,
			})
		}
	}

	// 3. List all remote data volumes and assets.
	vols, err := mgr.Store.ListVolumes(ctx, DataVolumePrefix)
	if err != nil {
		return rep, err
	}
	remoteAssets := make(map[string]storage.AssetInfo)
	for _, v := range vols {
		if opts.VolumeTag != "" && v.Tag != opts.VolumeTag {
			continue
		}
		assets, err := mgr.Store.List(ctx, v.Tag)
		if err != nil {
			continue
		}
		for _, a := range assets {
			if _, ok := ParseDataAssetName(a.Name); !ok {
				rep.Findings = append(rep.Findings, AuditFinding{
					Code:      "unknown_asset",
					Severity:  SeverityWarning,
					VolumeTag: v.Tag,
					AssetName: a.Name,
					Detail:    "unrecognized data asset filename",
				})
				continue
			}
			remoteAssets[v.Tag+"/"+a.Name] = a
		}
	}

	allBlobs, err := mgr.Index.Entries().ListAllBlobs()
	if err != nil {
		return rep, err
	}
	byBlob := make(map[[32]byte][]manifest.BlobRecord)
	knownKeys := make(map[string]struct{}, len(allBlobs))
	for _, b := range allBlobs {
		if b.GCState == manifest.BlobGCDeleted {
			continue
		}
		byBlob[b.BlobID] = append(byBlob[b.BlobID], b)
		knownKeys[b.ReleaseTag+"/"+FormatDataAssetName(b.BlobID)] = struct{}{}
	}

	// Detect remote orphan blobs not present in blob_locations.
	for key, ai := range remoteAssets {
		if _, ok := knownKeys[key]; !ok {
			rep.Findings = append(rep.Findings, AuditFinding{
				Code:      "orphan_blob",
				Severity:  SeverityInfo,
				VolumeTag: ai.VolumeTag,
				AssetName: ai.Name,
				Detail:    fmt.Sprintf("remote blob (%d bytes) absent from blob_locations", ai.Size),
			})
		}
	}

	// Cross-check live entries against remote replicas.
	live, err := mgr.Index.Entries().ListAll(false)
	if err != nil {
		return rep, err
	}
	liveRefBlobs := make(map[[32]byte]manifest.FileEntry)
	for _, e := range live {
		if e.Kind != manifest.KindFile {
			continue
		}
		if opts.PathPrefix != "" && !strings.HasPrefix(e.Path, opts.PathPrefix) {
			continue
		}
		for _, r := range e.Refs {
			liveRefBlobs[r.BlobID] = e
		}
	}

	for blobID, sampleEntry := range liveRefBlobs {
		locs := byBlob[blobID]
		surviving := 0
		var missing []manifest.BlobRecord
		for _, l := range locs {
			if opts.VolumeTag != "" && l.ReleaseTag != opts.VolumeTag {
				continue
			}
			key := l.ReleaseTag + "/" + FormatDataAssetName(l.BlobID)
			ai, ok := remoteAssets[key]
			if !ok {
				missing = append(missing, l)
				continue
			}
			surviving++
			if l.EncSize > 0 && ai.Size != l.EncSize {
				rep.Findings = append(rep.Findings, AuditFinding{
					Code:      "size_mismatch",
					Severity:  SeverityCritical,
					VolumeTag: l.ReleaseTag,
					AssetName: ai.Name,
					Path:      sampleEntry.Path,
					Detail:    fmt.Sprintf("remote size %d != manifest enc_size %d", ai.Size, l.EncSize),
				})
			}
		}

		if surviving == 0 {
			rep.Findings = append(rep.Findings, AuditFinding{
				Code:     "missing_blob",
				Severity: SeverityCritical,
				Path:     sampleEntry.Path,
				Detail:   fmt.Sprintf("0 surviving replicas for %s", FormatDataAssetName(blobID)),
			})
		} else {
			for _, m := range missing {
				rep.Findings = append(rep.Findings, AuditFinding{
					Code:      "degraded_replica",
					Severity:  SeverityWarning,
					VolumeTag: m.ReleaseTag,
					AssetName: FormatDataAssetName(blobID),
					Path:      sampleEntry.Path,
					Detail:    "replica missing remotely but another surviving replica exists",
				})
			}
		}
	}

	if !opts.Deep {
		return rep, nil
	}

	// 4. Deep streaming verification (S2 auth + keyed BLAKE3 + GHPK footer for packs).
	ek, err := mgr.Keyring.Current()
	if err != nil {
		return rep, err
	}
	rng := rand.New(rand.NewSource(opts.Seed))
	for blobID, sampleEntry := range liveRefBlobs {
		if opts.SamplePct > 0 && opts.SamplePct < 100 && rng.Intn(100) >= opts.SamplePct {
			continue
		}
		if opts.MaxBytes > 0 && rep.BytesVerified >= opts.MaxBytes {
			break
		}
		for _, l := range byBlob[blobID] {
			if opts.VolumeTag != "" && l.ReleaseTag != opts.VolumeTag {
				continue
			}
			assetName := FormatDataAssetName(blobID)
			rc, ai, err := mgr.Store.Get(ctx, l.ReleaseTag, assetName)
			if err != nil {
				continue
			}
			dr, err := crypto.NewDecryptReader(rc, mgr.Keyring, crypto.PurposeData, blobID)
			if err != nil {
				_ = rc.Close()
				rep.Findings = append(rep.Findings, AuditFinding{
					Code:      "blob_corrupt",
					Severity:  SeverityCritical,
					VolumeTag: l.ReleaseTag,
					AssetName: assetName,
					Path:      sampleEntry.Path,
					Detail:    err.Error(),
				})
				break
			}
			hasher, _ := blake3.NewKeyed(ek.HashKey[:])
			var tailBuf bytes.Buffer
			var readErr error
			var totalPlain int64
			buf := make([]byte, 32*1024)
			for {
				n, rerr := dr.Read(buf)
				if n > 0 {
					_, _ = hasher.Write(buf[:n])
					totalPlain += int64(n)
					if l.Kind == manifest.BlobPack && totalPlain <= 256*1024 {
						tailBuf.Write(buf[:n])
					}
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					readErr = rerr
					break
				}
			}
			_ = dr.Close()
			_ = rc.Close()

			rep.BlobsChecked++
			rep.BytesVerified += ai.Size
			if readErr != nil {
				rep.Findings = append(rep.Findings, AuditFinding{
					Code:      "blob_corrupt",
					Severity:  SeverityCritical,
					VolumeTag: l.ReleaseTag,
					AssetName: assetName,
					Path:      sampleEntry.Path,
					Detail:    readErr.Error(),
				})
				break
			}
			var got [32]byte
			hasher.Sum(got[:0])
			if got != blobID {
				rep.Findings = append(rep.Findings, AuditFinding{
					Code:      "blob_corrupt",
					Severity:  SeverityCritical,
					VolumeTag: l.ReleaseTag,
					AssetName: assetName,
					Path:      sampleEntry.Path,
					Detail:    "keyed BLAKE3 digest does not match blob_id",
				})
				break
			}
			if l.Kind == manifest.BlobPack && tailBuf.Len() == int(totalPlain) {
				if _, ferr := pack.ParseFooterBytes(tailBuf.Bytes(), pack.DefaultMaxPackEntries); ferr != nil {
					rep.Findings = append(rep.Findings, AuditFinding{
						Code:      "pack_footer_invalid",
						Severity:  SeverityCritical,
						VolumeTag: l.ReleaseTag,
						AssetName: assetName,
						Path:      sampleEntry.Path,
						Detail:    ferr.Error(),
					})
				}
			}
			break // Verified one surviving replica for this blob.
		}
	}

	return rep, nil
}
