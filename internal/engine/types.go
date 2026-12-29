package engine

import (
	"context"
	"log/slog"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
	"github.com/meraxes89/GHDrive/internal/volume"
)

const (
	DefaultUploadWorkers          = 4
	DefaultDownloadWorkers        = 4
	DefaultCommitEveryBlob        = 64
	DefaultCommitEveryOps         = 2000
	DefaultCommitEveryBytes int64 = 8 * 1024 * 1024
	DefaultCommitEveryTime        = 60 * time.Second
	DefaultMaxPendingOutbox       = 4
	DefaultMaxPendingBytes  int64 = 32 * 1024 * 1024
	DefaultMaxRAMBuffer     int64 = 8 * 1024 * 1024
	DefaultMaxStagingDisk   int64 = 512 * 1024 * 1024
	DefaultMaxDelete              = 1000
	DefaultShutdownTimeout        = 15 * time.Second
	DefaultCoalesceRatio          = 0.45
	DefaultCoalesceMinEntry       = 4
	DefaultMaxRangeRequests       = 6
	DefaultRangeMergeGap    int64 = 4 * 1024 * 1024 // 1 full S2 4 MiB frame gap
	DefaultMaxRangeRetries        = 2
	DefaultMaxConcPacks           = 2
	DefaultMaxOpenWriters         = 16
	DefaultAgedChunkTTL           = 1 * time.Hour
)

// EngineDeps holds all injected subsystem dependencies for Engine.
type EngineDeps struct {
	Config   *config.Config
	Keyring  *crypto.Keyring
	Store    storage.BlobStore
	Manifest *manifest.Manager
	Alloc    *volume.Allocator
	PackOpts pack.Options
	Now      func() time.Time
	Logger   *slog.Logger
}

// FilterRule is an ordered rclone-style include/exclude glob rule.
type FilterRule struct {
	Include bool
	Pattern string
}

// PushOptions configures an Engine.Push run.
type PushOptions struct {
	LocalRoot              string
	RemotePrefix           string
	DryRun                 bool
	SyncFirst              *bool // nil defaults to true
	NoIgnore               bool
	CreateEmptyDirs        bool
	ChecksumDiff           bool
	SizeOnly               bool
	NoHashFallback         bool
	MtimeTolerance         time.Duration
	Checkers               int
	VerifyDedup            bool
	RecoverOutbox          bool // Replace un-uploaded retired outbox seq with OpNoop
	DeleteRemote           bool
	DeleteExcluded         bool
	AllowDeleteOnScanError bool
	AllowEmptyRootDelete   bool
	MaxDelete              int // 0 => DefaultMaxDelete; -1 => unlimited
	Filters                []FilterRule
	FilterConfig           *FilterConfig // Optional extended size/age/exclude-if-present filters
	Backup                 BackupConfig
	UploadWorkers          int
	EncryptWorkers         int
	CommitEveryBlob        int
	CommitEveryOps         int
	CommitEveryBytes       int64
	CommitEveryTime        time.Duration
	MaxPendingOutboxEvents int
	MaxPendingOutboxBytes  int64
	MaxRAMBuffer           int64
	MaxStagingDiskBytes    int64
	AgedChunkTTL           time.Duration
	ShutdownTimeout        time.Duration
	ShutdownCtx            context.Context
	OnProgress             func(ProgressEvent)
	PauseWait              func(context.Context) error
	OrderBy                OrderBy
	Budget                 *TransferBudget
}

func (o *PushOptions) syncFirst() bool {
	if o.SyncFirst == nil {
		return true
	}
	return *o.SyncFirst
}

// PullOptions configures an Engine.Pull run.
type PullOptions struct {
	RemotePrefix       string
	LocalRoot          string
	DryRun             bool
	SyncFirst          *bool // nil defaults to true
	ChecksumVerify     bool
	SizeOnly           bool
	NoHashFallback     bool
	NoUpdateModtime    bool
	MtimeTolerance     time.Duration
	MtimeToleranceSet  bool // True when user explicitly passed --mtime-tolerance (disables auto-probe)
	Checkers           int
	Overwrite          *bool // nil defaults to true
	Filters            []FilterRule
	FilterConfig       *FilterConfig // Optional extended size/age/exclude-if-present filters
	DownloadWorkers    int
	CoalesceRatio      float64
	CoalesceMinEntries int
	MaxRangeRequests   int
	RangeMergeGap      int64
	MaxRangeRetries    int
	MaxConcurrentPacks int
	MaxOpenWriters     int
	OnProgress         func(ProgressEvent)
	PauseWait          func(context.Context) error
	OrderBy            OrderBy
	Budget             *TransferBudget
}

func (o *PullOptions) syncFirst() bool {
	if o.SyncFirst == nil {
		return true
	}
	return *o.SyncFirst
}

func (o *PullOptions) overwrite() bool {
	if o.Overwrite == nil {
		return true
	}
	return *o.Overwrite
}

// ProgressEvent is a throttled, JSON-ready progress update for S8.
type ProgressEvent struct {
	Time           time.Time `json:"time"`
	Phase          string    `json:"phase"`
	LogicalPath    string    `json:"path,omitempty"`
	BlobID         string    `json:"blob_id,omitempty"`
	BytesDone      int64     `json:"bytes_done"`
	BytesTotal     int64     `json:"bytes_total"`
	BytesWire      int64     `json:"bytes_wire"`
	BytesDeduped   int64     `json:"bytes_deduped,omitempty"`
	FilesDone      int       `json:"files_done"`
	FilesTotal     int       `json:"files_total"`
	ChecksDone     int       `json:"checks_done,omitempty"`
	ChecksTotal    int       `json:"checks_total,omitempty"`
	FilesSkipped   int       `json:"files_skipped,omitempty"`
	ErrorsCount    int       `json:"errors_count,omitempty"`
	ItemID         string    `json:"item_id,omitempty"`
	ItemState      string    `json:"item_state,omitempty"` // "active" | "done" | "error"
	ItemBytesDone  int64     `json:"item_bytes_done,omitempty"`
	ItemBytesTotal int64     `json:"item_bytes_total,omitempty"`
	SpeedBPS       float64   `json:"speed_bps,omitempty"`
	Message        string    `json:"message,omitempty"`
	Err            string    `json:"error,omitempty"`
}

// TransferResult summarizes a completed Push or Pull run.
type TransferResult struct {
	DryRun               bool
	FilesScanned         int
	FilesChecked         int
	FilesPlanned         int
	FilesSkipped         int
	FilesSkippedFast     int
	FilesSkippedHash     int
	MtimesHealed         int
	BytesHashed          int64
	PartChunksResumed    int
	EffectiveMtimeWindow time.Duration
	LimitReached         bool `json:"limit_reached,omitempty"`
	FilesSkippedLimit    int  `json:"files_skipped_limit,omitempty"`
	FilesDone            int
	FilesDeleted         int
	FilesBackedUp        int
	FilesFailed          int
	BlobsUploaded        int
	BlobsDeduped         int
	BlobsDownloaded      int
	RangeRequests        int
	RangeFallbacks       int
	ReplicaFailover      int
	BytesLogical         int64
	BytesWire            int64
	BytesSavedDedup      int64
	EventsCommitted      int
	Duration             time.Duration
	Warnings             []string
	Errors               []TransferError
}

func clampInt(v, def, minV, maxV int) int {
	if v <= 0 {
		return def
	}
	if v < minV {
		return minV
	}
	if v > maxV {
		return maxV
	}
	return v
}

// BoolPtr returns a pointer to b for optional boolean fields.
func BoolPtr(b bool) *bool { return &b }
