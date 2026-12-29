package manifest

import (
	"container/heap"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ErrNotFound is returned by ComputeDU when a non-empty prefix matches no live entries.
var ErrNotFound = errors.New("manifest: path not found")

// DUOptions configures an offline space-usage report from SQLite.
type DUOptions struct {
	Prefix string // "" for vault root, or validated POSIX prefix
	Depth  int    // Default: 1 (0 = summary only, -1 = all depths)
	TopN   int    // Default: 10 (0 = omit top files)
	SortBy string // "size" (default) | "count" | "name"
}

// DUFolder aggregates logical usage under one folder bucket.
type DUFolder struct {
	Path         string `json:"path"`
	LogicalBytes int64  `json:"logical_bytes"`
	FileCount    int64  `json:"file_count"`
	DirCount     int64  `json:"dir_count"`
}

// DUFile represents one entry in TopFiles.
type DUFile struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// DUReport summarizes logical usage, slice-level deduplication, and physical
// encrypted blob bytes for a vault or subtree.
type DUReport struct {
	Prefix                string     `json:"prefix"`
	LogicalBytes          int64      `json:"logical_bytes"`
	UniqueSlicePlainBytes int64      `json:"unique_slice_plain_bytes"`
	DedupSavedBytes       int64      `json:"dedup_saved_bytes"`
	DedupRatio            float64    `json:"dedup_ratio"`
	PhysicalBlobEncBytes  int64      `json:"physical_blob_enc_bytes"`
	HasSharedPacks        bool       `json:"has_shared_packs"`
	FileCount             int64      `json:"file_count"`
	DirCount              int64      `json:"dir_count"`
	Folders               []DUFolder `json:"folders"`
	TopFiles              []DUFile   `json:"top_files,omitempty"`
	LastSyncedAt          *time.Time `json:"last_synced_at,omitempty"`
	RemoteChecked         bool       `json:"remote_checked"`
}

type sliceKey struct {
	blobID [32]byte
	offset int64
	length int64
}

type fileMinHeap []DUFile

func (h fileMinHeap) Len() int           { return len(h) }
func (h fileMinHeap) Less(i, j int) bool { return h[i].Bytes < h[j].Bytes }
func (h fileMinHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *fileMinHeap) Push(x any)        { *h = append(*h, x.(DUFile)) }
func (h *fileMinHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	*h = old[:n-1]
	return it
}

// ComputeDU scans live entries (excluding tombstones) in a single pass with
// bounded Top-K heap and true slice-level deduplication (never negative on
// shared 64 MiB packfiles).
func (idx *Index) ComputeDU(ctx context.Context, opts DUOptions) (DUReport, error) {
	prefix := strings.Trim(strings.TrimSpace(strings.ReplaceAll(opts.Prefix, "\\", "/")), "/")
	if prefix != "" {
		if err := ValidateLogicalPath(prefix); err != nil {
			return DUReport{}, err
		}
	}
	if opts.Depth == 0 && opts.TopN == 0 && opts.SortBy == "" {
		opts.Depth = 1
		opts.TopN = 10
	}
	topN := opts.TopN
	if topN < 0 {
		topN = 0
	}
	sortBy := strings.ToLower(strings.TrimSpace(opts.SortBy))
	if sortBy == "" {
		sortBy = "size"
	}

	rep := DUReport{Prefix: prefix}
	if raw, ok, err := idx.GetState("last_synced_at"); err == nil && ok && raw != "" {
		if ts, perr := time.Parse(time.RFC3339, raw); perr == nil {
			rep.LastSyncedAt = &ts
		}
	}

	var rows *sql.Rows
	var err error
	if prefix == "" {
		rows, err = idx.db.QueryContext(ctx,
			`SELECT path, kind, size, refs_blob FROM entries WHERE kind != ? ORDER BY path ASC`,
			KindTombstone,
		)
	} else {
		hi := prefix + "0" // ASCII '0' is '/' + 1, exact subtree range guard (never matches prefix2/)
		rows, err = idx.db.QueryContext(ctx,
			`SELECT path, kind, size, refs_blob FROM entries WHERE kind != ? AND (path = ? OR (path >= ? AND path < ?)) ORDER BY path ASC`,
			KindTombstone, prefix, prefix+"/", hi,
		)
	}
	if err != nil {
		return rep, fmt.Errorf("query du entries: %w", err)
	}
	defer rows.Close()

	folders := make(map[string]*DUFolder)
	seenSlices := make(map[sliceKey]struct{})
	seenBlobs := make(map[[32]byte]struct{})
	var topH fileMinHeap
	matched := 0

	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		var (
			p    string
			kind EntryKind
			size int64
			refs []byte
		)
		if err := rows.Scan(&p, &kind, &size, &refs); err != nil {
			return rep, err
		}
		matched++

		rel := p
		if prefix != "" {
			if p == prefix {
				rel = ""
			} else {
				rel = strings.TrimPrefix(p, prefix+"/")
			}
		}

		if kind == KindDir {
			rep.DirCount++
			if rel != "" && opts.Depth != 0 {
				if bk := duBucket(prefix, rel, opts.Depth); bk != "" {
					f := getOrCreateFolder(folders, bk)
					f.DirCount++
				}
			}
			continue
		}

		// KindFile
		rep.FileCount++
		rep.LogicalBytes += size

		if len(refs) > 0 {
			decoded, derr := DecodeRefs(refs)
			if derr == nil {
				for _, r := range decoded {
					sk := sliceKey{blobID: r.BlobID, offset: r.Offset, length: r.Length}
					if _, dup := seenSlices[sk]; !dup {
						seenSlices[sk] = struct{}{}
						rep.UniqueSlicePlainBytes += r.Length
					}
					seenBlobs[r.BlobID] = struct{}{}
				}
			}
		}

		if topN > 0 {
			item := DUFile{Path: p, Bytes: size}
			if topH.Len() < topN {
				heap.Push(&topH, item)
			} else if size > topH[0].Bytes {
				topH[0] = item
				heap.Fix(&topH, 0)
			}
		}

		if opts.Depth != 0 && rel != "" {
			bk := duBucket(prefix, rel, opts.Depth)
			if bk != "" {
				f := getOrCreateFolder(folders, bk)
				f.LogicalBytes += size
				f.FileCount++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return rep, err
	}

	if prefix != "" && matched == 0 {
		return rep, ErrNotFound
	}

	rep.DedupSavedBytes = rep.LogicalBytes - rep.UniqueSlicePlainBytes
	if rep.DedupSavedBytes < 0 {
		rep.DedupSavedBytes = 0
	}
	denom := rep.UniqueSlicePlainBytes
	if denom < 1 {
		denom = 1
	}
	if rep.LogicalBytes > 0 {
		rep.DedupRatio = float64(rep.LogicalBytes) / float64(denom)
	}

	// Canonical 1-replica physical encrypted bytes across referenced blobs.
	for blobID := range seenBlobs {
		var encSize int64
		var refCount int
		err := idx.db.QueryRowContext(ctx,
			`SELECT COALESCE(MIN(enc_size), 0) FROM blob_locations WHERE blob_id = ? AND gc_state != ?`,
			blobID[:], BlobGCDeleted,
		).Scan(&encSize)
		if err == nil {
			rep.PhysicalBlobEncBytes += encSize
		}
		if err := idx.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM blob_locations WHERE blob_id = ? AND gc_state != ?`,
			blobID[:], BlobGCDeleted,
		).Scan(&refCount); err == nil && refCount > 1 {
			rep.HasSharedPacks = true
		}
	}

	rep.Folders = make([]DUFolder, 0, len(folders))
	for _, f := range folders {
		rep.Folders = append(rep.Folders, *f)
	}
	sort.Slice(rep.Folders, func(i, j int) bool {
		switch sortBy {
		case "count":
			if rep.Folders[i].FileCount != rep.Folders[j].FileCount {
				return rep.Folders[i].FileCount > rep.Folders[j].FileCount
			}
		case "name":
			return rep.Folders[i].Path < rep.Folders[j].Path
		default: // "size"
			if rep.Folders[i].LogicalBytes != rep.Folders[j].LogicalBytes {
				return rep.Folders[i].LogicalBytes > rep.Folders[j].LogicalBytes
			}
		}
		return rep.Folders[i].Path < rep.Folders[j].Path
	})

	if topH.Len() > 0 {
		rep.TopFiles = make([]DUFile, topH.Len())
		for i := topH.Len() - 1; i >= 0; i-- {
			rep.TopFiles[i] = heap.Pop(&topH).(DUFile)
		}
	}

	return rep, nil
}

func getOrCreateFolder(m map[string]*DUFolder, p string) *DUFolder {
	if f, ok := m[p]; ok {
		return f
	}
	f := &DUFolder{Path: p}
	m[p] = f
	return f
}

func duBucket(prefix, rel string, depth int) string {
	idx := strings.LastIndexByte(rel, '/')
	if idx < 0 {
		return "" // root-level file (counted in summary, not folder list)
	}
	dirPart := rel[:idx]
	segs := strings.Split(dirPart, "/")
	if depth > 0 && len(segs) > depth {
		segs = segs[:depth]
	}
	b := strings.Join(segs, "/")
	if prefix == "" {
		return b
	}
	return prefix + "/" + b
}
