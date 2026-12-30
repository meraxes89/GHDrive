package volume

import (
	"context"
	"io"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/zeebo/blake3"
)

// RepairResult reports how many missing blob_locations rows were verified and restored.
type RepairResult struct {
	Scanned  int
	Repaired int
}

// RepairMissingLocations scans vol-* releases for live blobs that have zero
// live rows in blob_locations, verifies full S2 decryption + keyed BLAKE3 == blob_id,
// and commits OpBlobState(live) for verified recoveries.
func RepairMissingLocations(ctx context.Context, mgr *manifest.Manager) (RepairResult, error) {
	var res RepairResult
	ek, err := mgr.Keyring.Current()
	if err != nil {
		return res, err
	}

	live, err := mgr.Index.Entries().ListAll(false)
	if err != nil {
		return res, err
	}
	missing := make(map[[32]byte]struct{})
	for _, e := range live {
		if e.Kind != manifest.KindFile {
			continue
		}
		for _, r := range e.Refs {
			locs, err := mgr.Index.Entries().GetBlobLocations(r.BlobID)
			if err != nil {
				return res, err
			}
			hasLive := false
			for _, l := range locs {
				if l.GCState == manifest.BlobGCLive {
					hasLive = true
					break
				}
			}
			if !hasLive {
				missing[r.BlobID] = struct{}{}
			}
		}
	}
	if len(missing) == 0 {
		return res, nil
	}

	vols, err := mgr.Store.ListVolumes(ctx, DataVolumePrefix)
	if err != nil {
		return res, err
	}

	var ops []manifest.EventOp
	for _, v := range vols {
		assets, err := mgr.Store.List(ctx, v.Tag)
		if err != nil {
			continue
		}
		for _, a := range assets {
			blobID, ok := ParseDataAssetName(a.Name)
			if !ok {
				continue
			}
			if _, want := missing[blobID]; !want {
				continue
			}
			res.Scanned++

			rc, _, err := mgr.Store.Get(ctx, v.Tag, a.Name)
			if err != nil {
				continue
			}
			dr, err := crypto.NewDecryptReader(rc, mgr.Keyring, crypto.PurposeData, blobID)
			if err != nil {
				_ = rc.Close()
				continue
			}
			hasher, _ := blake3.NewKeyed(ek.HashKey[:])
			_, rerr := io.Copy(hasher, dr)
			_ = dr.Close()
			_ = rc.Close()
			if rerr != nil {
				continue
			}
			var got [32]byte
			hasher.Sum(got[:0])
			if got != blobID {
				continue
			}
			ops = append(ops, manifest.EventOp{
				Kind:       manifest.OpBlobState,
				BlobID:     blobID,
				ReleaseTag: v.Tag,
				BlobState:  manifest.BlobGCLive,
			})
			delete(missing, blobID)
			res.Repaired++
		}
	}

	if len(ops) > 0 {
		if _, _, err := mgr.CommitBatch(ctx, ops); err != nil {
			return res, err
		}
	}
	return res, nil
}
