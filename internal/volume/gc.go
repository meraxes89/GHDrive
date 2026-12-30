package volume

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/storage"
)

const (
	DefaultBlobRetireGrace = 7 * 24 * time.Hour
	DefaultOrphanGrace     = 7 * 24 * time.Hour
	DefaultMetaEventGrace  = 7 * 24 * time.Hour
	DefaultMetaSnapGrace   = 7 * 24 * time.Hour
	MinSafeGrace           = 1 * time.Hour
	DefaultMinKeepSnaps    = 2
	DefaultGCFlushBatch    = 50
)

// ActionKind identifies one planned GC operation.
type ActionKind string

const (
	ActionRetireBlob     ActionKind = "retire_blob"
	ActionCancelRetire   ActionKind = "cancel_retire"
	ActionSweepBlob      ActionKind = "sweep_blob"
	ActionRetireDup      ActionKind = "retire_dup"
	ActionDeleteOrphan   ActionKind = "delete_orphan"
	ActionDeleteEvent    ActionKind = "delete_event"
	ActionDeleteSnapshot ActionKind = "delete_snapshot"
	ActionDeleteVolume   ActionKind = "delete_volume"
)

// GCAction describes one planned or executed GC action.
type GCAction struct {
	Kind      ActionKind
	VolumeTag string
	AssetName string
	BlobID    [32]byte
	Bytes     int64
	Reason    string
	Executed  bool
	Error     string
}

// DeviceActivity is an advisory report of last-seen HLC per device.
type DeviceActivity struct {
	DeviceID     string
	LastEventHLC manifest.HLC
	Age          time.Duration
}

// GCPlan summarizes planned/executed GC work.
type GCPlan struct {
	Actions  []GCAction
	Devices  []DeviceActivity
	Deleted  int
	Retired  int
	Canceled int
}

// GCOptions configures PlanAndRunGC.
type GCOptions struct {
	Execute          bool
	SkipSync         bool
	IgnoreQuarantine bool
	PruneDuplicates  bool
	UnsafeZeroGrace  bool
	BlobRetireGrace  time.Duration
	OrphanGrace      time.Duration
	MetaEventGrace   time.Duration
	MetaSnapGrace    time.Duration
	MinKeepSnapshots int
	MaxDeletes       int
	FlushBatchSize   int
	Now              func() time.Time
}

func (o *GCOptions) normalize() error {
	if o.BlobRetireGrace == 0 {
		o.BlobRetireGrace = DefaultBlobRetireGrace
	}
	if o.OrphanGrace == 0 {
		o.OrphanGrace = DefaultOrphanGrace
	}
	if o.MetaEventGrace == 0 {
		o.MetaEventGrace = DefaultMetaEventGrace
	}
	if o.MetaSnapGrace == 0 {
		o.MetaSnapGrace = DefaultMetaSnapGrace
	}
	if o.MinKeepSnapshots == 0 {
		o.MinKeepSnapshots = DefaultMinKeepSnaps
	}
	if o.FlushBatchSize <= 0 {
		o.FlushBatchSize = DefaultGCFlushBatch
	}
	if !o.UnsafeZeroGrace {
		for _, g := range []struct {
			name string
			dur  time.Duration
		}{
			{"BlobRetireGrace", o.BlobRetireGrace},
			{"OrphanGrace", o.OrphanGrace},
			{"MetaEventGrace", o.MetaEventGrace},
			{"MetaSnapGrace", o.MetaSnapGrace},
		} {
			if g.dur < MinSafeGrace {
				return fmt.Errorf("%w: %s=%s < %s (pass UnsafeZeroGrace to override)", ErrUnsafeGrace, g.name, g.dur, MinSafeGrace)
			}
		}
		if o.MinKeepSnapshots < 2 {
			return fmt.Errorf("%w: MinKeepSnapshots=%d < 2", ErrUnsafeGrace, o.MinKeepSnapshots)
		}
	}
	return nil
}

// RunGC holds manifest.lock across sync, safety gates, planning, and optional
// execution (defaults to dry-run when opts.Execute == false).
func RunGC(ctx context.Context, mgr *manifest.Manager, opts GCOptions) (GCPlan, error) {
	if err := opts.normalize(); err != nil {
		return GCPlan{}, err
	}
	now := time.Now()
	if opts.Now != nil {
		now = opts.Now()
	}

	lk, err := manifest.AcquireLock(mgr.StateDir)
	if err != nil {
		return GCPlan{}, err
	}
	defer lk.Release()

	if !opts.SkipSync {
		if _, err := mgr.SyncWithLockHeld(ctx); err != nil {
			return GCPlan{}, err
		}
	}

	// Safety gates before planning deletions.
	pending, err := mgr.Index.Outbox().HasPending()
	if err != nil {
		return GCPlan{}, err
	}
	if pending {
		return GCPlan{}, fmt.Errorf("%w: pending local outbox events", ErrGCBlocked)
	}
	qs, err := mgr.Index.Quarantine().List()
	if err != nil {
		return GCPlan{}, err
	}
	if len(qs) > 0 && !opts.IgnoreQuarantine {
		return GCPlan{}, fmt.Errorf("%w: %d quarantined event(s) present", ErrGCBlocked, len(qs))
	}

	plan, err := planGC(ctx, mgr, opts, now)
	if err != nil {
		return plan, err
	}
	if !opts.Execute {
		return plan, nil
	}
	return executeGC(ctx, mgr, opts, plan)
}

func planGC(ctx context.Context, mgr *manifest.Manager, opts GCOptions, now time.Time) (GCPlan, error) {
	var plan GCPlan

	// Advisory device staleness report.
	devHLCs, err := mgr.Index.Entries().ListDeviceLastHLC()
	if err == nil {
		for dev, h := range devHLCs {
			age := time.Duration(0)
			if !h.IsZero() {
				age = now.Sub(time.UnixMilli(h.WallMS))
			}
			plan.Devices = append(plan.Devices, DeviceActivity{
				DeviceID:     dev,
				LastEventHLC: h,
				Age:          age,
			})
		}
		sort.Slice(plan.Devices, func(i, j int) bool { return plan.Devices[i].DeviceID < plan.Devices[j].DeviceID })
	}

	protected, err := mgr.Index.Entries().ProtectedBlobIDs()
	if err != nil {
		return plan, err
	}

	// 1. Committed blobs from blob_locations.
	allBlobs, err := mgr.Index.Entries().ListAllBlobs()
	if err != nil {
		return plan, err
	}
	byBlob := make(map[[32]byte][]manifest.BlobRecord)
	knownAsset := make(map[string]manifest.BlobRecord)
	for _, b := range allBlobs {
		byBlob[b.BlobID] = append(byBlob[b.BlobID], b)
		knownAsset[b.ReleaseTag+"/"+FormatDataAssetName(b.BlobID)] = b
	}

	for blobID, locs := range byBlob {
		_, isProt := protected[blobID]
		if isProt {
			var liveLocs []manifest.BlobRecord
			for _, l := range locs {
				if l.GCState == manifest.BlobGCRetiring {
					plan.Actions = append(plan.Actions, GCAction{
						Kind:      ActionCancelRetire,
						VolumeTag: l.ReleaseTag,
						AssetName: FormatDataAssetName(l.BlobID),
						BlobID:    l.BlobID,
						Reason:    "live reference reappeared",
					})
				} else if l.GCState == manifest.BlobGCLive {
					liveLocs = append(liveLocs, l)
				}
			}
			if opts.PruneDuplicates && len(liveLocs) > 1 {
				sort.Slice(liveLocs, func(i, j int) bool {
					if c := manifest.CompareHLC(liveLocs[i].CreatedHLC, liveLocs[j].CreatedHLC); c != 0 {
						return c < 0
					}
					return liveLocs[i].ReleaseTag < liveLocs[j].ReleaseTag
				})
				canon := liveLocs[0]
				if ai, herr := mgr.Store.Head(ctx, canon.ReleaseTag, FormatDataAssetName(canon.BlobID)); herr == nil && (canon.EncSize == 0 || ai.Size == canon.EncSize) {
					for _, dup := range liveLocs[1:] {
						plan.Actions = append(plan.Actions, GCAction{
							Kind:      ActionRetireDup,
							VolumeTag: dup.ReleaseTag,
							AssetName: FormatDataAssetName(dup.BlobID),
							BlobID:    dup.BlobID,
							Bytes:     dup.EncSize,
							Reason:    "redundant live replica",
						})
					}
				}
			}
			continue
		}

		// Unprotected blob: two-phase retire -> sweep.
		for _, l := range locs {
			switch l.GCState {
			case manifest.BlobGCLive:
				plan.Actions = append(plan.Actions, GCAction{
					Kind:      ActionRetireBlob,
					VolumeTag: l.ReleaseTag,
					AssetName: FormatDataAssetName(l.BlobID),
					BlobID:    l.BlobID,
					Bytes:     l.EncSize,
					Reason:    "unreferenced (phase 1 retire)",
				})
			case manifest.BlobGCRetiring:
				age := time.Duration(0)
				if !l.GCMarkedHLC.IsZero() {
					age = now.Sub(time.UnixMilli(l.GCMarkedHLC.WallMS))
				}
				if age >= opts.BlobRetireGrace {
					plan.Actions = append(plan.Actions, GCAction{
						Kind:      ActionSweepBlob,
						VolumeTag: l.ReleaseTag,
						AssetName: FormatDataAssetName(l.BlobID),
						BlobID:    l.BlobID,
						Bytes:     l.EncSize,
						Reason:    fmt.Sprintf("retired for %s >= %s", age.Round(time.Second), opts.BlobRetireGrace),
					})
				}
			}
		}
	}

	// 2. Scan remote volumes for orphans, obsolete meta-*, and empty sealed volumes.
	allVols, err := mgr.Store.ListVolumes(ctx, "")
	if err != nil {
		return plan, err
	}

	// Track highest-numbered volume per (prefix, devID) so we NEVER delete any
	// device's active/highest volume.
	highestSeq := make(map[string]int)
	for _, v := range allVols {
		prefix, dev, seq, ok := ParseVolumeTag(v.Tag)
		if !ok {
			continue
		}
		key := prefix + dev
		if seq > highestSeq[key] {
			highestSeq[key] = seq
		}
	}

	// 2a. Verify snapshots in meta-snap-* before planning any meta-* deletions.
	var verifiedSnaps []manifest.SnapshotMeta
	for _, v := range allVols {
		if !strings.HasPrefix(v.Tag, SnapVolumePrefix) {
			continue
		}
		assets, err := mgr.Store.List(ctx, v.Tag)
		if err != nil {
			continue
		}
		for _, a := range assets {
			if _, _, _, ok := manifest.ParseSnapAssetName(a.Name); !ok {
				continue
			}
			rc, _, err := mgr.Store.Get(ctx, v.Tag, a.Name)
			if err != nil {
				continue
			}
			enc, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				continue
			}
			plain, err := manifest.DecryptMetaBlob(mgr.Keyring, "meta", a.Name, enc, manifest.MaxSnapPlainBytes)
			if err != nil {
				continue
			}
			hdr, err := manifest.ReadSnapshotHeader(plain)
			if err != nil {
				continue
			}
			verifiedSnaps = append(verifiedSnaps, manifest.SnapshotMeta{
				ReleaseTag: v.Tag,
				AssetName:  a.Name,
				Header:     hdr,
			})
		}
	}

	sort.Slice(verifiedSnaps, func(i, j int) bool {
		c := manifest.Compare(verifiedSnaps[i].Header.CreatedHLC, verifiedSnaps[i].Header.DeviceID,
			verifiedSnaps[j].Header.CreatedHLC, verifiedSnaps[j].Header.DeviceID)
		if c != 0 {
			return c > 0
		}
		return verifiedSnaps[i].Header.SnapSeq > verifiedSnaps[j].Header.SnapSeq
	})

	survivingSnaps := make(map[string]bool)
	nonDom := manifest.SelectNonDominatedSnapshots(verifiedSnaps)
	for _, s := range nonDom {
		survivingSnaps[s.AssetName] = true
	}
	for i := 0; i < len(verifiedSnaps) && i < opts.MinKeepSnapshots; i++ {
		survivingSnaps[verifiedSnaps[i].AssetName] = true
	}

	anchorSeqSet := make(manifest.SeqSet)
	for _, s := range verifiedSnaps {
		if !survivingSnaps[s.AssetName] {
			continue
		}
		age := now.Sub(time.UnixMilli(s.Header.CreatedHLC.WallMS))
		if age >= opts.MetaEventGrace {
			anchorSeqSet.Merge(s.Header.IncludedSeq)
		}
	}

	for _, s := range verifiedSnaps {
		if survivingSnaps[s.AssetName] {
			continue
		}
		age := now.Sub(time.UnixMilli(s.Header.CreatedHLC.WallMS))
		if age < opts.MetaSnapGrace {
			continue
		}
		dominated := false
		for _, keep := range verifiedSnaps {
			if !survivingSnaps[keep.AssetName] {
				continue
			}
			if keep.Header.IncludedSeq.Dominates(s.Header.IncludedSeq) &&
				manifest.CompareHLC(keep.Header.PurgeFloorHLC, s.Header.PurgeFloorHLC) >= 0 {
				dominated = true
				break
			}
		}
		if dominated {
			plan.Actions = append(plan.Actions, GCAction{
				Kind:      ActionDeleteSnapshot,
				VolumeTag: s.ReleaseTag,
				AssetName: s.AssetName,
				Reason:    "dominated by surviving verified snapshots",
			})
		}
	}

	// 2b. Scan data and event volumes for orphans, covered events, and empty sealed volumes.
	for _, v := range allVols {
		if v.Tag == manifest.VaultTag {
			continue
		}
		prefix, dev, seq, ok := ParseVolumeTag(v.Tag)
		if !ok {
			continue
		}
		isHighest := seq == highestSeq[prefix+dev]

		if v.AssetCount == 0 && !isHighest {
			plan.Actions = append(plan.Actions, GCAction{
				Kind:      ActionDeleteVolume,
				VolumeTag: v.Tag,
				Reason:    "sealed empty volume",
			})
			continue
		}

		assets, err := mgr.Store.List(ctx, v.Tag)
		if err != nil {
			continue
		}

		if prefix == DataVolumePrefix {
			for _, a := range assets {
				blobID, ok := ParseDataAssetName(a.Name)
				if !ok {
					// Strict allowlist: never touch unrecognized assets.
					continue
				}
				if _, isKnown := knownAsset[v.Tag+"/"+a.Name]; isKnown {
					continue
				}
				if _, isProt := protected[blobID]; isProt {
					continue
				}
				age := now.Sub(a.UpdatedAt)
				if age >= opts.OrphanGrace {
					plan.Actions = append(plan.Actions, GCAction{
						Kind:      ActionDeleteOrphan,
						VolumeTag: v.Tag,
						AssetName: a.Name,
						BlobID:    blobID,
						Bytes:     a.Size,
						Reason:    fmt.Sprintf("uncommitted orphan aged %s >= %s", age.Round(time.Second), opts.OrphanGrace),
					})
				}
			}
		} else if prefix == MetaVolumePrefix {
			for _, a := range assets {
				_, edev, eseq, ok := manifest.ParseEventAssetName(a.Name)
				if !ok {
					continue
				}
				if anchorSeqSet.Contains(edev, eseq) {
					plan.Actions = append(plan.Actions, GCAction{
						Kind:      ActionDeleteEvent,
						VolumeTag: v.Tag,
						AssetName: a.Name,
						Reason:    "covered by verified snapshot >= MetaEventGrace old",
					})
				}
			}
		}
	}

	return plan, nil
}

func executeGC(ctx context.Context, mgr *manifest.Manager, opts GCOptions, plan GCPlan) (GCPlan, error) {
	var pendingOps []manifest.EventOp
	flushOps := func() error {
		if len(pendingOps) == 0 {
			return nil
		}
		fctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, _, err := mgr.CommitBatchWithLockHeld(fctx, pendingOps); err != nil {
			return err
		}
		pendingOps = nil
		return nil
	}

	deletesDone := 0
	for i := range plan.Actions {
		act := &plan.Actions[i]
		if err := ctx.Err(); err != nil {
			_ = flushOps()
			return plan, err
		}
		switch act.Kind {
		case ActionRetireBlob, ActionRetireDup:
			pendingOps = append(pendingOps, manifest.EventOp{
				Kind:       manifest.OpBlobState,
				BlobID:     act.BlobID,
				ReleaseTag: act.VolumeTag,
				BlobState:  manifest.BlobGCRetiring,
			})
			act.Executed = true
			plan.Retired++
		case ActionCancelRetire:
			pendingOps = append(pendingOps, manifest.EventOp{
				Kind:       manifest.OpBlobState,
				BlobID:     act.BlobID,
				ReleaseTag: act.VolumeTag,
				BlobState:  manifest.BlobGCLive,
			})
			act.Executed = true
			plan.Canceled++
		case ActionSweepBlob:
			if opts.MaxDeletes > 0 && deletesDone >= opts.MaxDeletes {
				continue
			}
			err := mgr.Store.Delete(ctx, act.VolumeTag, act.AssetName)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				act.Error = err.Error()
				continue
			}
			act.Executed = true
			deletesDone++
			plan.Deleted++
			pendingOps = append(pendingOps, manifest.EventOp{
				Kind:       manifest.OpBlobState,
				BlobID:     act.BlobID,
				ReleaseTag: act.VolumeTag,
				BlobState:  manifest.BlobGCDeleted,
			})
		case ActionDeleteOrphan, ActionDeleteEvent, ActionDeleteSnapshot:
			if opts.MaxDeletes > 0 && deletesDone >= opts.MaxDeletes {
				continue
			}
			err := mgr.Store.Delete(ctx, act.VolumeTag, act.AssetName)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				act.Error = err.Error()
				continue
			}
			act.Executed = true
			deletesDone++
			plan.Deleted++
		case ActionDeleteVolume:
			err := mgr.Store.DeleteVolume(ctx, act.VolumeTag)
			if err != nil && !errors.Is(err, storage.ErrNotFound) && !errors.Is(err, storage.ErrVolumeNotEmpty) {
				act.Error = err.Error()
				continue
			}
			if err == nil {
				act.Executed = true
				plan.Deleted++
			}
		}

		if len(pendingOps) >= opts.FlushBatchSize {
			if err := flushOps(); err != nil {
				return plan, err
			}
		}
	}

	if err := flushOps(); err != nil {
		return plan, err
	}
	return plan, nil
}
