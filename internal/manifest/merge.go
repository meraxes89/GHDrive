package manifest

import (
	"sort"
	"strings"
)

// ShouldWin reports whether incoming entry (inHLC, inDev) strictly beats
// existing entry (curHLC, curDev) in the deterministic LWW total order.
func ShouldWin(inHLC HLC, inDev string, curHLC HLC, curDev string) bool {
	return Compare(inHLC, inDev, curHLC, curDev) > 0
}

// SnapshotMeta pairs a remote snapshot asset reference with its decoded header.
type SnapshotMeta struct {
	ReleaseTag string
	AssetName  string
	Header     SnapHeader
}

// SelectNonDominatedSnapshots sorts snapshots descending by (CreatedHLC, DeviceID, SnapSeq)
// and returns the minimal covering set of snapshots whose IncludedSeq sets are not
// dominated by already-selected snapshots.
func SelectNonDominatedSnapshots(snaps []SnapshotMeta) []SnapshotMeta {
	if len(snaps) <= 1 {
		return snaps
	}
	ordered := make([]SnapshotMeta, len(snaps))
	copy(ordered, snaps)
	sort.Slice(ordered, func(i, j int) bool {
		c := Compare(ordered[i].Header.CreatedHLC, ordered[i].Header.DeviceID, ordered[j].Header.CreatedHLC, ordered[j].Header.DeviceID)
		if c != 0 {
			return c > 0
		}
		return ordered[i].Header.SnapSeq > ordered[j].Header.SnapSeq
	})

	covered := make(SeqSet)
	var selected []SnapshotMeta
	for _, s := range ordered {
		if len(selected) > 0 && covered.Dominates(s.Header.IncludedSeq) {
			continue
		}
		selected = append(selected, s)
		covered.Merge(s.Header.IncludedSeq)
	}
	return selected
}

// TreeConflict describes a POSIX file-vs-directory hierarchy collision.
type TreeConflict struct {
	FilePath       string // Live KindFile entry
	DescendantPath string // Live entry nested under FilePath+"/"
}

// DetectTreeConflicts returns all file-vs-descendant collisions across live paths.
// Runs in O(N log N) over sorted live entries (path -> kind).
func DetectTreeConflicts(live []FileEntry) []TreeConflict {
	files := make(map[string]struct{}, len(live))
	for _, e := range live {
		if e.Kind == KindFile {
			files[e.Path] = struct{}{}
		}
	}
	if len(files) == 0 {
		return nil
	}

	var conflicts []TreeConflict
	for _, e := range live {
		if e.Kind == KindTombstone {
			continue
		}
		// Walk every ancestor prefix of e.Path.
		p := e.Path
		for {
			idx := strings.LastIndexByte(p, '/')
			if idx <= 0 {
				break
			}
			ancestor := p[:idx]
			if _, isFile := files[ancestor]; isFile {
				conflicts = append(conflicts, TreeConflict{
					FilePath:       ancestor,
					DescendantPath: e.Path,
				})
			}
			p = ancestor
		}
	}
	return conflicts
}
