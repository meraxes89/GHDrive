package engine

import (
	"fmt"
	"sort"
	"strings"
)

// OrderField selects the sort key for transfer dispatch order.
type OrderField uint8

const (
	OrderName OrderField = iota // Default: deterministic lexical path order
	OrderSize
	OrderModTime
)

// OrderBy configures deterministic transfer ordering.
type OrderBy struct {
	Field OrderField
	Desc  bool
}

// ParseOrderBy parses "<field>[,asc|ascending|desc|descending]".
func ParseOrderBy(s string) (OrderBy, error) {
	raw := strings.TrimSpace(strings.ToLower(s))
	if raw == "" {
		return OrderBy{Field: OrderName}, nil
	}
	fieldStr, dirStr, hasDir := strings.Cut(raw, ",")
	var ob OrderBy
	switch strings.TrimSpace(fieldStr) {
	case "name":
		ob.Field = OrderName
	case "size":
		ob.Field = OrderSize
	case "modtime":
		ob.Field = OrderModTime
	default:
		return ob, fmt.Errorf("%w: invalid --order-by field %q (expected name, size, or modtime)", ErrInvalidConfig, fieldStr)
	}
	if hasDir {
		switch strings.TrimSpace(dirStr) {
		case "asc", "ascending":
			ob.Desc = false
		case "desc", "descending":
			ob.Desc = true
		default:
			return ob, fmt.Errorf("%w: invalid --order-by direction %q (expected asc or desc)", ErrInvalidConfig, dirStr)
		}
	}
	return ob, nil
}

func sortScannedFiles(files []ScannedFile, ob OrderBy) {
	if len(files) <= 1 {
		return
	}
	sort.SliceStable(files, func(i, j int) bool {
		a, b := files[i], files[j]
		var cmp int
		switch ob.Field {
		case OrderSize:
			if a.Size < b.Size {
				cmp = -1
			} else if a.Size > b.Size {
				cmp = 1
			}
		case OrderModTime:
			if a.ModTimeNS < b.ModTimeNS {
				cmp = -1
			} else if a.ModTimeNS > b.ModTimeNS {
				cmp = 1
			}
		}
		if cmp != 0 {
			if ob.Desc {
				return cmp > 0
			}
			return cmp < 0
		}
		if ob.Field == OrderName && ob.Desc {
			return a.LogicalPath > b.LogicalPath
		}
		return a.LogicalPath < b.LogicalPath
	})
}

func sortBlobPlans(plans []blobFetchPlan, ob OrderBy) {
	if len(plans) <= 1 {
		return
	}
	planMetrics := func(bp blobFetchPlan) (size int64, mtime int64, first string) {
		for i, it := range bp.Items {
			size += it.Ref.Length
			if i == 0 || it.Target.Entry.ModTimeNS > mtime {
				mtime = it.Target.Entry.ModTimeNS
			}
			if i == 0 || it.Target.Entry.Path < first {
				first = it.Target.Entry.Path
			}
		}
		return
	}
	sort.SliceStable(plans, func(i, j int) bool {
		sa, ma, fa := planMetrics(plans[i])
		sb, mb, fb := planMetrics(plans[j])
		var cmp int
		switch ob.Field {
		case OrderSize:
			if sa < sb {
				cmp = -1
			} else if sa > sb {
				cmp = 1
			}
		case OrderModTime:
			if ma < mb {
				cmp = -1
			} else if ma > mb {
				cmp = 1
			}
		}
		if cmp != 0 {
			if ob.Desc {
				return cmp > 0
			}
			return cmp < 0
		}
		if ob.Field == OrderName && ob.Desc {
			return fa > fb
		}
		return fa < fb
	})
}

func sortPullTargets(targets []pullTarget, ob OrderBy) {
	if len(targets) <= 1 {
		return
	}
	sort.SliceStable(targets, func(i, j int) bool {
		a, b := targets[i].Entry, targets[j].Entry
		var cmp int
		switch ob.Field {
		case OrderSize:
			if a.Size < b.Size {
				cmp = -1
			} else if a.Size > b.Size {
				cmp = 1
			}
		case OrderModTime:
			if a.ModTimeNS < b.ModTimeNS {
				cmp = -1
			} else if a.ModTimeNS > b.ModTimeNS {
				cmp = 1
			}
		}
		if cmp != 0 {
			if ob.Desc {
				return cmp > 0
			}
			return cmp < 0
		}
		if ob.Field == OrderName && ob.Desc {
			return a.Path > b.Path
		}
		return a.Path < b.Path
	})
}
