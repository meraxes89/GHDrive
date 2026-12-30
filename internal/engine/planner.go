package engine

import (
	"fmt"
	"sort"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
)

type pullPlanKind uint8

const (
	planFullPack pullPlanKind = iota
	planRangePack
)

type pullTarget struct {
	Entry     manifest.FileEntry
	LocalPath string // Absolute path on disk
	RelPath   string // Relative path inside LocalRoot (POSIX)
}

type packFetchItem struct {
	Target         pullTarget
	Ref            pack.BlobRef
	FrameRange     crypto.FrameRange
	IntraFrameSkip int64
}

type mergedSpan struct {
	StartByte int64 // Inclusive encrypted byte offset (frame header start)
	EndByte   int64 // Inclusive encrypted byte offset
	FirstFrm  uint64
	LastFrm   uint64
	Items     []packFetchItem
}

type blobFetchPlan struct {
	BlobID   [32]byte
	Kind     pullPlanKind
	Replicas []manifest.BlobRecord
	EncSize  int64
	Items    []packFetchItem
	Spans    []mergedSpan
	Warning  string
}

type pullPlan struct {
	EmptyFiles   []pullTarget
	BlobPlans    []blobFetchPlan
	ChunkedFiles []pullTarget
}

// buildPullPlan groups requested pullTargets into:
//   - EmptyFiles (0 B)
//   - BlobPlans (single-ref pack/standalone, frame-aligned full vs range coalesced)
//   - ChunkedFiles (multi-ref >=64 MiB files using .ghdrive-part WriteAt resume)
func buildPullPlan(
	targets []pullTarget,
	idx *manifest.Index,
	frameSize uint32,
	supportsRange bool,
	opts PullOptions,
) (pullPlan, error) {
	var plan pullPlan
	if frameSize == 0 {
		frameSize = crypto.DefaultFrameSize
	}
	coalesceRatio := opts.CoalesceRatio
	if coalesceRatio <= 0 {
		coalesceRatio = DefaultCoalesceRatio
	}
	coalesceMin := opts.CoalesceMinEntries
	if coalesceMin <= 0 {
		coalesceMin = DefaultCoalesceMinEntry
	}
	maxRanges := opts.MaxRangeRequests
	if maxRanges <= 0 {
		maxRanges = DefaultMaxRangeRequests
	}
	mergeGap := opts.RangeMergeGap
	if mergeGap < 0 {
		mergeGap = 0
	} else if mergeGap == 0 {
		mergeGap = DefaultRangeMergeGap
	}

	byBlob := make(map[[32]byte][]packFetchItem)
	var blobOrder [][32]byte

	for _, t := range targets {
		if t.Entry.Size == 0 || len(t.Entry.Refs) == 0 {
			plan.EmptyFiles = append(plan.EmptyFiles, t)
			continue
		}
		if len(t.Entry.Refs) > 1 {
			plan.ChunkedFiles = append(plan.ChunkedFiles, t)
			continue
		}
		ref := t.Entry.Refs[0]
		fr, skip, err := pack.FrameRangeForRef(ref, frameSize)
		if err != nil {
			return plan, fmt.Errorf("plan %s: %w", t.Entry.Path, err)
		}
		if _, seen := byBlob[ref.BlobID]; !seen {
			blobOrder = append(blobOrder, ref.BlobID)
		}
		byBlob[ref.BlobID] = append(byBlob[ref.BlobID], packFetchItem{
			Target:         t,
			Ref:            ref,
			FrameRange:     fr,
			IntraFrameSkip: skip,
		})
	}

	for _, blobID := range blobOrder {
		items := byBlob[blobID]
		replicas, warning, err := selectReplicas(idx, blobID)
		if err != nil {
			return plan, err
		}
		encSize := replicas[0].EncSize
		blobKind := replicas[0].Kind

		// Sort items by ascending Offset for bounded-FD sequential streaming.
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].Ref.Offset != items[j].Ref.Offset {
				return items[i].Ref.Offset < items[j].Ref.Offset
			}
			return items[i].Target.Entry.Path < items[j].Target.Entry.Path
		})

		spans := mergeFrameSpans(items, mergeGap)
		var wireBytes int64
		for _, sp := range spans {
			wireBytes += sp.EndByte - sp.StartByte + 1
		}

		kind := planRangePack
		if !supportsRange ||
			blobKind == manifest.BlobStandalone ||
			len(items) >= coalesceMin ||
			len(spans) >= maxRanges ||
			(encSize > 0 && float64(wireBytes)/float64(encSize) >= coalesceRatio) {
			kind = planFullPack
		}

		plan.BlobPlans = append(plan.BlobPlans, blobFetchPlan{
			BlobID:   blobID,
			Kind:     kind,
			Replicas: replicas,
			EncSize:  encSize,
			Items:    items,
			Spans:    spans,
			Warning:  warning,
		})
	}

	return plan, nil
}

// selectReplicas returns non-deleted replicas sorted with BlobGCLive first.
// Falls back to BlobGCRetiring only if zero live replicas exist (with warning).
func selectReplicas(idx *manifest.Index, blobID [32]byte) ([]manifest.BlobRecord, string, error) {
	all, err := idx.Entries().GetBlobLocations(blobID)
	if err != nil {
		return nil, "", err
	}
	var live, retiring []manifest.BlobRecord
	for _, r := range all {
		switch r.GCState {
		case manifest.BlobGCLive:
			live = append(live, r)
		case manifest.BlobGCRetiring:
			retiring = append(retiring, r)
		}
	}
	sort.Slice(live, func(i, j int) bool { return live[i].ReleaseTag < live[j].ReleaseTag })
	sort.Slice(retiring, func(i, j int) bool { return retiring[i].ReleaseTag < retiring[j].ReleaseTag })

	if len(live) > 0 {
		return live, "", nil
	}
	if len(retiring) > 0 {
		return retiring, fmt.Sprintf("blob %x has no live replica; falling back to retiring replica %s", blobID[:8], retiring[0].ReleaseTag), nil
	}
	return nil, "", fmt.Errorf("%w: blob %x", ErrNoLiveReplica, blobID[:8])
}

// mergeFrameSpans merges overlapping or nearby FrameRange spans separated by <= mergeGap bytes.
func mergeFrameSpans(items []packFetchItem, mergeGap int64) []mergedSpan {
	if len(items) == 0 {
		return nil
	}
	sorted := make([]packFetchItem, len(items))
	copy(sorted, items)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].FrameRange.StartByte != sorted[j].FrameRange.StartByte {
			return sorted[i].FrameRange.StartByte < sorted[j].FrameRange.StartByte
		}
		return sorted[i].Ref.Offset < sorted[j].Ref.Offset
	})

	spans := []mergedSpan{{
		StartByte: sorted[0].FrameRange.StartByte,
		EndByte:   sorted[0].FrameRange.EndByte,
		FirstFrm:  sorted[0].FrameRange.FirstFrame,
		LastFrm:   sorted[0].FrameRange.LastFrame,
		Items:     []packFetchItem{sorted[0]},
	}}

	for _, it := range sorted[1:] {
		cur := &spans[len(spans)-1]
		if it.FrameRange.StartByte <= cur.EndByte+mergeGap+1 {
			if it.FrameRange.EndByte > cur.EndByte {
				cur.EndByte = it.FrameRange.EndByte
			}
			if it.FrameRange.LastFrame > cur.LastFrm {
				cur.LastFrm = it.FrameRange.LastFrame
			}
			cur.Items = append(cur.Items, it)
		} else {
			spans = append(spans, mergedSpan{
				StartByte: it.FrameRange.StartByte,
				EndByte:   it.FrameRange.EndByte,
				FirstFrm:  it.FrameRange.FirstFrame,
				LastFrm:   it.FrameRange.LastFrame,
				Items:     []packFetchItem{it},
			})
		}
	}
	return spans
}
