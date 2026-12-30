package engine

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
)

type commitUnit struct {
	ops          []manifest.EventOp
	blobCount    int
	estBytes     int64
	queueDeletes []string // logical paths to delete from transfer_queue AFTER remote commit succeeds
	filesDone    int
}

// batchCommitter batches manifest EventOps across count, op-count, byte-size,
// and wall-time triggers with two-tier outbox backpressure.
type batchCommitter struct {
	mgr       *manifest.Manager
	now       func() time.Time
	backup    BackupConfig
	everyBlob int
	everyOps  int
	everyByte int64
	everyTime time.Duration
	maxOutEvt int
	maxOutByt int64

	mu              sync.Mutex
	pendingOps      []manifest.EventOp
	pendingBlobs    int
	pendingBytes    int64
	pendingDeletes  []string
	pendingFiles    int
	lastFlush       time.Time
	eventsCommitted int
	filesCommitted  int
	filesBackedUp   int
	failedOutEvents int
	failedOutBytes  int64
	outboxHalted    bool
}

func newBatchCommitter(mgr *manifest.Manager, now func() time.Time, opts PushOptions) *batchCommitter {
	everyBlob := opts.CommitEveryBlob
	if everyBlob <= 0 {
		everyBlob = DefaultCommitEveryBlob
	}
	everyOps := opts.CommitEveryOps
	if everyOps <= 0 {
		everyOps = DefaultCommitEveryOps
	}
	everyByte := opts.CommitEveryBytes
	if everyByte <= 0 || everyByte >= manifest.MaxEventPlainBytes {
		everyByte = DefaultCommitEveryBytes
	}
	everyTime := opts.CommitEveryTime
	if everyTime <= 0 {
		everyTime = DefaultCommitEveryTime
	}
	maxOutEvt := opts.MaxPendingOutboxEvents
	if maxOutEvt <= 0 {
		maxOutEvt = DefaultMaxPendingOutbox
	}
	maxOutByt := opts.MaxPendingOutboxBytes
	if maxOutByt <= 0 {
		maxOutByt = DefaultMaxPendingBytes
	}
	return &batchCommitter{
		mgr:       mgr,
		now:       now,
		backup:    opts.Backup,
		everyBlob: everyBlob,
		everyOps:  everyOps,
		everyByte: everyByte,
		everyTime: everyTime,
		maxOutEvt: maxOutEvt,
		maxOutByt: maxOutByt,
		lastFlush: now(),
	}
}

func estimateOpBytes(op manifest.EventOp) int64 {
	n := int64(128 + len(op.Path) + len(op.OldPath) + len(op.ChunkAlgo))
	n += int64(len(op.Refs)) * 48
	for _, b := range op.InlineBlobs {
		n += int64(96 + len(b.ReleaseTag) + len(b.DeviceID))
	}
	return n
}

func (c *batchCommitter) add(ctx context.Context, u commitUnit) error {
	c.mu.Lock()
	if c.outboxHalted {
		c.mu.Unlock()
		return ErrCommitBackpressure
	}
	ops := u.ops
	if c.backup.Enabled() {
		expanded := make([]manifest.EventOp, 0, len(ops)*2)
		for _, op := range ops {
			if op.Kind == manifest.OpPut && op.EntryKind == manifest.KindFile && !c.backup.IsInBackupDir(op.Path) {
				old, exists, gerr := c.mgr.Index.Entries().Get(op.Path)
				if gerr != nil {
					c.mu.Unlock()
					return gerr
				}
				if exists && old.Kind == manifest.KindFile {
					bp, berr := c.backup.BackupPath(op.Path)
					if berr != nil {
						c.mu.Unlock()
						return berr
					}
					expanded = append(expanded, backupPutOp(bp, old))
					c.filesBackedUp++
				}
			}
			expanded = append(expanded, op)
		}
		ops = expanded
	}
	c.pendingOps = append(c.pendingOps, ops...)
	c.pendingBlobs += u.blobCount
	if u.estBytes > 0 {
		c.pendingBytes += u.estBytes
	} else {
		for _, op := range ops {
			c.pendingBytes += estimateOpBytes(op)
		}
	}
	c.pendingDeletes = append(c.pendingDeletes, u.queueDeletes...)
	c.pendingFiles += u.filesDone

	shouldFlush := c.pendingBlobs >= c.everyBlob ||
		len(c.pendingOps) >= c.everyOps ||
		c.pendingBytes >= c.everyByte ||
		c.now().Sub(c.lastFlush) >= c.everyTime
	c.mu.Unlock()

	if shouldFlush {
		return c.flush(ctx)
	}
	return nil
}

func (c *batchCommitter) flush(ctx context.Context) error {
	c.mu.Lock()
	if len(c.pendingOps) == 0 {
		c.mu.Unlock()
		return nil
	}
	ops := c.pendingOps
	deletes := c.pendingDeletes
	estBytes := c.pendingBytes
	files := c.pendingFiles
	c.pendingOps = nil
	c.pendingBlobs = 0
	c.pendingBytes = 0
	c.pendingDeletes = nil
	c.pendingFiles = 0
	c.lastFlush = c.now()
	c.mu.Unlock()

	_, _, err := c.mgr.CommitBatch(ctx, ops)
	if err != nil {
		// Distinguish local durability errors (fail fast) vs remote upload failure
		// (already persisted in outbox_events; apply two-tier backpressure).
		if errors.Is(err, manifest.ErrInvalidOp) || errors.Is(err, manifest.ErrInvalidPath) || errors.Is(err, manifest.ErrClockSkew) {
			return err
		}
		if hasPending, perr := c.mgr.Index.Outbox().HasPending(); perr == nil && hasPending {
			c.mu.Lock()
			c.failedOutEvents++
			c.failedOutBytes += estBytes
			if c.failedOutEvents >= c.maxOutEvt || c.failedOutBytes >= c.maxOutByt {
				c.outboxHalted = true
				c.mu.Unlock()
				return ErrCommitBackpressure
			}
			c.mu.Unlock()
			return err
		}
		return err
	}

	// Only remove transfer_queue rows AFTER remote commit succeeded.
	for _, lp := range deletes {
		_ = c.mgr.Index.Transfers().Delete("upload", lp)
	}
	c.mu.Lock()
	c.eventsCommitted++
	c.filesCommitted += files
	c.mu.Unlock()
	return nil
}

func (c *batchCommitter) backedUp() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.filesBackedUp
}

func (c *batchCommitter) stats() (events, files int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.eventsCommitted, c.filesCommitted
}
