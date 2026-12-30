package volume

import (
	"context"
	"strings"

	"github.com/meraxes89/GHDrive/internal/manifest"
)

// StatusReport separates logical, unique, live, replica, retiring, orphan, and
// dead-pack-slice bytes so operators see accurate dedup and overhead figures.
type StatusReport struct {
	DataVolumes              int
	MetaVolumes              int
	LiveFiles                int
	LogicalBytes             int64
	UniquePlainBytes         int64
	LiveEncBytes             int64
	DuplicateReplicaEncBytes int64
	RetiringEncBytes         int64
	OrphanEncBytes           int64
	DeadPackSlicePlainBytes  int64
	MetaEncBytes             int64
}

// ComputeStatus builds a point-in-time usage and overhead report.
func ComputeStatus(ctx context.Context, mgr *manifest.Manager) (StatusReport, error) {
	var rep StatusReport

	live, err := mgr.Index.Entries().ListAll(false)
	if err != nil {
		return rep, err
	}
	liveSliceBytes := make(map[[32]byte]int64)
	seenUnique := make(map[[32]byte]struct{})
	for _, e := range live {
		if e.Kind != manifest.KindFile {
			continue
		}
		rep.LiveFiles++
		rep.LogicalBytes += e.Size
		for _, r := range e.Refs {
			liveSliceBytes[r.BlobID] += r.Length
			if _, ok := seenUnique[r.BlobID]; !ok {
				seenUnique[r.BlobID] = struct{}{}
				rep.UniquePlainBytes += r.Length
			}
		}
	}

	allBlobs, err := mgr.Index.Entries().ListAllBlobs()
	if err != nil {
		return rep, err
	}
	seenLive := make(map[[32]byte]bool)
	knownAssets := make(map[string]struct{}, len(allBlobs))
	for _, b := range allBlobs {
		if b.GCState == manifest.BlobGCDeleted {
			continue
		}
		knownAssets[b.ReleaseTag+"/"+FormatDataAssetName(b.BlobID)] = struct{}{}
		switch b.GCState {
		case manifest.BlobGCLive:
			if !seenLive[b.BlobID] {
				seenLive[b.BlobID] = true
				rep.LiveEncBytes += b.EncSize
				if b.Kind == manifest.BlobPack && b.PlainSize > liveSliceBytes[b.BlobID] {
					rep.DeadPackSlicePlainBytes += b.PlainSize - liveSliceBytes[b.BlobID]
				}
			} else {
				rep.DuplicateReplicaEncBytes += b.EncSize
			}
		case manifest.BlobGCRetiring:
			rep.RetiringEncBytes += b.EncSize
		}
	}

	vols, err := mgr.Store.ListVolumes(ctx, "")
	if err != nil {
		return rep, err
	}
	for _, v := range vols {
		switch {
		case strings.HasPrefix(v.Tag, DataVolumePrefix):
			rep.DataVolumes++
			if assets, err := mgr.Store.List(ctx, v.Tag); err == nil {
				for _, a := range assets {
					if _, ok := ParseDataAssetName(a.Name); !ok {
						continue
					}
					if _, known := knownAssets[v.Tag+"/"+a.Name]; !known {
						rep.OrphanEncBytes += a.Size
					}
				}
			}
		case strings.HasPrefix(v.Tag, MetaVolumePrefix):
			rep.MetaVolumes++
			if assets, err := mgr.Store.List(ctx, v.Tag); err == nil {
				for _, a := range assets {
					rep.MetaEncBytes += a.Size
				}
			}
		}
	}
	return rep, nil
}
