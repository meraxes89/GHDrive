package manifest

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/storage"
)

// eventReplayer scans unsealed meta volumes, prefetches encrypted events with
// a byte-bounded sliding window, quarantines invalid/skewed events, and
// commits valid events strictly in HLC order.
type eventReplayer struct {
	store   storage.BlobStore
	keyring *crypto.Keyring
	idx     *Index
	maxDrft time.Duration
	now     func() time.Time
}

func (r eventReplayer) replay(ctx context.Context, vols []storage.VolumeInfo, opts SyncOptions) (applied, quarantined int, warnings []string, err error) {
	nowMS := r.now().UnixMilli()
	maxDriftMS := r.maxDrft.Milliseconds()
	purgeFloor, err := r.idx.GetPurgeFloorHLC()
	if err != nil {
		return 0, 0, nil, err
	}
	qRepo := r.idx.Quarantine()

	// Pre-filter sealed_volumes before parallel Store.List.
	var eventVols []storage.VolumeInfo
	for _, v := range vols {
		if v.Tag == VaultTag || strings.HasPrefix(v.Tag, SnapTagPrefix) {
			continue
		}
		if !opts.FullScan {
			if sealed, serr := r.idx.IsVolumeSealed(v.Tag); serr == nil && sealed {
				continue
			}
		}
		eventVols = append(eventVols, v)
	}
	if len(eventVols) == 0 {
		return 0, 0, nil, nil
	}
	sort.Slice(eventVols, func(i, j int) bool { return eventVols[i].Tag < eventVols[j].Tag })

	volAssets, err := r.listVolumesParallel(ctx, eventVols, opts)
	if err != nil {
		return applied, quarantined, warnings, err
	}

	quarantinedSet := make(map[string]struct{})
	if qs, qerr := qRepo.List(); qerr == nil {
		for _, q := range qs {
			quarantinedSet[q.AssetName] = struct{}{}
		}
	}

	type pendingAsset struct {
		volTag  string
		name    string
		estSize int64
		hlc     HLC
		devID   string
		seq     uint64
	}
	var toApply []pendingAsset

	for i, v := range eventVols {
		for _, a := range volAssets[i] {
			hlc, devID, seq, ok := ParseEventAssetName(a.Name)
			if !ok {
				continue
			}
			if _, isQ := quarantinedSet[a.Name]; isQ {
				continue
			}
			done, err := r.idx.HasAppliedEvent(devID, seq)
			if err != nil {
				return applied, quarantined, warnings, err
			}
			if done {
				continue
			}
			if hlc.WallMS > nowMS+maxDriftMS {
				_ = qRepo.Record(QuarantinedEvent{
					AssetName:  a.Name,
					ReleaseTag: v.Tag,
					DeviceID:   devID,
					Seq:        seq,
					HLC:        hlc,
					Reason:     "future_clock",
					Detail:     fmt.Sprintf("event wall_ms=%d > now_ms=%d + max_drift", hlc.WallMS, nowMS),
					DetectedAt: r.now().Unix(),
				})
				quarantined++
				warnings = append(warnings, fmt.Sprintf("quarantined future-clock event %s from %s", a.Name, devID))
				continue
			}
			if hlc.WallMS > nowMS+WarnClockDrift.Milliseconds() {
				warnings = append(warnings, fmt.Sprintf("clock drift warning on event %s (>5m ahead)", a.Name))
			}
			if !purgeFloor.IsZero() && CompareHLC(hlc, purgeFloor) < 0 {
				_ = qRepo.Record(QuarantinedEvent{
					AssetName:  a.Name,
					ReleaseTag: v.Tag,
					DeviceID:   devID,
					Seq:        seq,
					HLC:        hlc,
					Reason:     "before_purge_floor",
					Detail:     fmt.Sprintf("event hlc=%d.%d < purge_floor=%d.%d", hlc.WallMS, hlc.Logical, purgeFloor.WallMS, purgeFloor.Logical),
					DetectedAt: r.now().Unix(),
				})
				quarantined++
				continue
			}
			est := a.Size
			if est <= 0 {
				est = 64 * 1024
			}
			toApply = append(toApply, pendingAsset{volTag: v.Tag, name: a.Name, estSize: est, hlc: hlc, devID: devID, seq: seq})
		}
	}

	if len(toApply) == 0 {
		return applied, quarantined, warnings, nil
	}

	sort.Slice(toApply, func(i, j int) bool {
		c := Compare(toApply[i].hlc, toApply[i].devID, toApply[j].hlc, toApply[j].devID)
		if c != 0 {
			return c < 0
		}
		return toApply[i].seq < toApply[j].seq
	})

	prefetchWorkers := opts.PrefetchWorkers
	if prefetchWorkers > len(toApply) {
		prefetchWorkers = len(toApply)
	}
	type prefetchedEvent struct {
		pa       pendingAsset
		ev       *Event
		reserved int64
		corrupt  bool
		detail   string
		err      error
	}

	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelFetch()

	var budgetMu sync.Mutex
	budgetCond := sync.NewCond(&budgetMu)
	var inFlightBytes int64
	var inFlightCount int
	acquireBudget := func(est int64) bool {
		budgetMu.Lock()
		defer budgetMu.Unlock()
		for inFlightCount > 0 && inFlightBytes+est > opts.MaxPrefetchRAM && fetchCtx.Err() == nil {
			budgetCond.Wait()
		}
		if fetchCtx.Err() != nil {
			return false
		}
		inFlightBytes += est
		inFlightCount++
		return true
	}
	releaseBudget := func(est int64) {
		budgetMu.Lock()
		inFlightBytes -= est
		inFlightCount--
		budgetCond.Broadcast()
		budgetMu.Unlock()
	}
	wakeCancel := context.AfterFunc(fetchCtx, func() {
		budgetMu.Lock()
		budgetCond.Broadcast()
		budgetMu.Unlock()
	})
	defer wakeCancel()

	slotChs := make([]chan prefetchedEvent, len(toApply))
	for i := range slotChs {
		slotChs[i] = make(chan prefetchedEvent, 1)
	}
	var jobIdx atomic.Int64
	var fetchWG sync.WaitGroup
	for w := 0; w < prefetchWorkers; w++ {
		fetchWG.Add(1)
		go func() {
			defer fetchWG.Done()
			for {
				idx := int(jobIdx.Add(1) - 1)
				if idx >= len(toApply) || fetchCtx.Err() != nil {
					return
				}
				pa := toApply[idx]
				if !acquireBudget(pa.estSize) {
					slotChs[idx] <- prefetchedEvent{pa: pa, err: fetchCtx.Err()}
					return
				}
				rc, _, gerr := r.store.Get(fetchCtx, pa.volTag, pa.name)
				if gerr != nil {
					releaseBudget(pa.estSize)
					slotChs[idx] <- prefetchedEvent{pa: pa, err: gerr}
					cancelFetch()
					return
				}
				enc, rerr := io.ReadAll(rc)
				_ = rc.Close()
				if rerr != nil {
					releaseBudget(pa.estSize)
					slotChs[idx] <- prefetchedEvent{pa: pa, err: rerr}
					cancelFetch()
					return
				}
				plain, derr := DecryptMetaBlob(r.keyring, "meta", pa.name, enc, MaxEventPlainBytes)
				if derr != nil {
					slotChs[idx] <- prefetchedEvent{pa: pa, reserved: pa.estSize, corrupt: true, detail: derr.Error()}
					continue
				}
				ev, decErr := DecodeEvent(plain)
				if decErr != nil {
					slotChs[idx] <- prefetchedEvent{pa: pa, reserved: pa.estSize, corrupt: true, detail: decErr.Error()}
					continue
				}
				slotChs[idx] <- prefetchedEvent{pa: pa, ev: ev, reserved: pa.estSize}
			}
		}()
	}

	opts.emit(SyncProgress{
		Phase:   SyncPhaseReplay,
		Done:    0,
		Total:   len(toApply),
		Message: fmt.Sprintf("replaying %d events", len(toApply)),
	})

	var batch []BatchEventItem
	var batchOps int
	curHLC, err := r.idx.GetLocalHLC()
	if err != nil {
		cancelFetch()
		fetchWG.Wait()
		return applied, quarantined, warnings, err
	}
	flushBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		if berr := r.idx.ApplyEventBatch(batch, curHLC); berr != nil {
			return berr
		}
		applied += len(batch)
		batch = batch[:0]
		batchOps = 0
		return nil
	}

	for i, ch := range slotChs {
		pf := <-ch
		if pf.reserved > 0 {
			releaseBudget(pf.reserved)
		}
		if pf.err != nil {
			cancelFetch()
			fetchWG.Wait()
			_ = flushBatch()
			return applied, quarantined, warnings, pf.err
		}
		if pf.corrupt {
			if ferr := flushBatch(); ferr != nil {
				cancelFetch()
				fetchWG.Wait()
				return applied, quarantined, warnings, ferr
			}
			_ = qRepo.Record(QuarantinedEvent{
				AssetName:  pf.pa.name,
				ReleaseTag: pf.pa.volTag,
				DeviceID:   pf.pa.devID,
				Seq:        pf.pa.seq,
				HLC:        pf.pa.hlc,
				Reason:     "corrupt",
				Detail:     pf.detail,
				DetectedAt: r.now().Unix(),
			})
			quarantined++
			continue
		}
		nextHLC, oerr := Observe(curHLC, pf.ev.HLC, nowMS)
		if oerr != nil {
			cancelFetch()
			fetchWG.Wait()
			_ = flushBatch()
			return applied, quarantined, warnings, oerr
		}
		curHLC = nextHLC
		batch = append(batch, BatchEventItem{
			AssetName:  pf.pa.name,
			ReleaseTag: pf.pa.volTag,
			Event:      pf.ev,
		})
		batchOps += len(pf.ev.Ops)
		if len(batch) >= opts.ApplyBatchSize || batchOps >= defaultSyncApplyBatchOps {
			if ferr := flushBatch(); ferr != nil {
				cancelFetch()
				fetchWG.Wait()
				return applied, quarantined, warnings, ferr
			}
		}
		opts.emit(SyncProgress{
			Phase:   SyncPhaseReplay,
			Done:    i + 1,
			Total:   len(toApply),
			Message: fmt.Sprintf("applied %d/%d events (%d volumes)", applied+len(batch), len(toApply), len(eventVols)),
		})
	}
	if ferr := flushBatch(); ferr != nil {
		cancelFetch()
		fetchWG.Wait()
		return applied, quarantined, warnings, ferr
	}
	fetchWG.Wait()
	return applied, quarantined, warnings, nil
}

func (r eventReplayer) listVolumesParallel(ctx context.Context, eventVols []storage.VolumeInfo, opts SyncOptions) ([][]storage.AssetInfo, error) {
	volAssets := make([][]storage.AssetInfo, len(eventVols))
	listWorkers := defaultSyncListWorkers
	if listWorkers > len(eventVols) {
		listWorkers = len(eventVols)
	}
	listCtx, cancelList := context.WithCancel(ctx)
	defer cancelList()
	var listWG sync.WaitGroup
	var listErrOnce sync.Once
	var listErr error
	var listedCount atomic.Int64
	listJobs := make(chan int, len(eventVols))
	for i := range eventVols {
		listJobs <- i
	}
	close(listJobs)
	opts.emit(SyncProgress{
		Phase:   SyncPhaseScanVolumes,
		Done:    0,
		Total:   len(eventVols),
		Message: fmt.Sprintf("scanning %d meta volumes", len(eventVols)),
	})
	for w := 0; w < listWorkers; w++ {
		listWG.Add(1)
		go func() {
			defer listWG.Done()
			for idx := range listJobs {
				if listCtx.Err() != nil {
					return
				}
				assets, lerr := r.store.List(listCtx, eventVols[idx].Tag)
				if lerr != nil {
					listErrOnce.Do(func() {
						listErr = lerr
						cancelList()
					})
					return
				}
				volAssets[idx] = assets
				done := int(listedCount.Add(1))
				opts.emit(SyncProgress{
					Phase:   SyncPhaseScanVolumes,
					Done:    done,
					Total:   len(eventVols),
					Message: fmt.Sprintf("scanning volumes (%d/%d)", done, len(eventVols)),
				})
			}
		}()
	}
	listWG.Wait()
	return volAssets, listErr
}
