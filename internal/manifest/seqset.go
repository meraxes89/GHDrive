package manifest

import "sort"

// SeqRange represents an inclusive range [Lo, Hi] of event sequence numbers (>= 1).
type SeqRange struct {
	Lo uint64
	Hi uint64
}

// SeqSet maps deviceID -> sorted, merged, non-overlapping []SeqRange.
type SeqSet map[string][]SeqRange

// Clone returns a deep copy of s.
func (s SeqSet) Clone() SeqSet {
	if s == nil {
		return nil
	}
	out := make(SeqSet, len(s))
	for dev, ranges := range s {
		cp := make([]SeqRange, len(ranges))
		copy(cp, ranges)
		out[dev] = cp
	}
	return out
}

// Insert adds seq (>= 1) for deviceID and coalesces adjacent/overlapping ranges.
func (s SeqSet) Insert(deviceID string, seq uint64) {
	if seq == 0 {
		return
	}
	s[deviceID] = normalizeRanges(append(s[deviceID], SeqRange{Lo: seq, Hi: seq}))
}

// Contains reports whether (deviceID, seq) is covered by s.
func (s SeqSet) Contains(deviceID string, seq uint64) bool {
	if seq == 0 {
		return false
	}
	ranges := s[deviceID]
	idx := sort.Search(len(ranges), func(i int) bool {
		return ranges[i].Hi >= seq
	})
	return idx < len(ranges) && ranges[idx].Lo <= seq && seq <= ranges[idx].Hi
}

// Merge unions all ranges from other into s.
func (s SeqSet) Merge(other SeqSet) {
	for dev, ranges := range other {
		if len(ranges) == 0 {
			continue
		}
		combined := make([]SeqRange, 0, len(s[dev])+len(ranges))
		combined = append(combined, s[dev]...)
		combined = append(combined, ranges...)
		s[dev] = normalizeRanges(combined)
	}
}

// Dominates reports whether s covers every (deviceID, seq) covered by other.
func (s SeqSet) Dominates(other SeqSet) bool {
	for dev, oRanges := range other {
		if len(oRanges) == 0 {
			continue
		}
		sRanges := s[dev]
		if len(sRanges) == 0 {
			return false
		}
		for _, or := range oRanges {
			if !rangesCover(sRanges, or) {
				return false
			}
		}
	}
	return true
}

func normalizeRanges(in []SeqRange) []SeqRange {
	if len(in) == 0 {
		return nil
	}
	filtered := make([]SeqRange, 0, len(in))
	for _, r := range in {
		if r.Lo == 0 {
			r.Lo = 1
		}
		if r.Hi < r.Lo {
			continue
		}
		filtered = append(filtered, r)
	}
	if len(filtered) == 0 {
		return nil
	}
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Lo != filtered[j].Lo {
			return filtered[i].Lo < filtered[j].Lo
		}
		return filtered[i].Hi < filtered[j].Hi
	})
	out := filtered[:1]
	for _, r := range filtered[1:] {
		last := &out[len(out)-1]
		if r.Lo <= last.Hi || (last.Hi < ^uint64(0) && r.Lo == last.Hi+1) {
			if r.Hi > last.Hi {
				last.Hi = r.Hi
			}
		} else {
			out = append(out, r)
		}
	}
	return out
}

func rangesCover(sorted []SeqRange, target SeqRange) bool {
	// sorted is already normalized (non-overlapping, non-adjacent).
	idx := sort.Search(len(sorted), func(i int) bool {
		return sorted[i].Hi >= target.Lo
	})
	return idx < len(sorted) && sorted[idx].Lo <= target.Lo && sorted[idx].Hi >= target.Hi
}
