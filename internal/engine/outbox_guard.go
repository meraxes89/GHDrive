package engine

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/storage"
)

// outboxGuardedSync enforces S6 Contract #3 by running:
//  1. Manifest.SyncPull(ctx) — pull remote snapshots, events & OpBlobState WITHOUT flushing outbox.
//  2. Inspect every pending outbox_events row against fresh blob_locations.
//     If any referenced blob is BlobGCRetiring or BlobGCDeleted, check store.Head:
//     - exists remotely -> mark applied locally and surface ErrOutboxBlobRetired.
//     - ErrNotFound -> either halt with ErrOutboxBlobRetired or (when recoverOutbox)
//     replace that un-uploaded seq with an empty OpNoop event to keep SeqSet contiguous.
//  3. Manifest.FlushOutbox(ctx) — publish only approved events.
func (e *Engine) outboxGuardedSync(ctx context.Context, recoverOutbox bool) (manifest.SyncResult, error) {
	res, err := e.deps.Manifest.SyncPull(ctx)
	if err != nil {
		return res, err
	}

	pending, err := e.deps.Manifest.Index.Outbox().List()
	if err != nil {
		return res, err
	}

	for _, rec := range pending {
		enc, rerr := os.ReadFile(rec.EncPath)
		if rerr != nil {
			return res, fmt.Errorf("%w: read outbox %s: %v", ErrOutboxBlobRetired, rec.AssetName, rerr)
		}
		plain, derr := manifest.DecryptMetaBlob(e.deps.Keyring, "meta", rec.AssetName, enc, manifest.MaxEventPlainBytes)
		if derr != nil {
			return res, fmt.Errorf("%w: decrypt outbox %s: %v", ErrOutboxBlobRetired, rec.AssetName, derr)
		}
		ev, derr := manifest.DecodeEvent(plain)
		if derr != nil {
			return res, fmt.Errorf("%w: decode outbox %s: %v", ErrOutboxBlobRetired, rec.AssetName, derr)
		}

		blockedBlob := ""
		for _, op := range ev.Ops {
			if op.Kind != manifest.OpPut && op.Kind != manifest.OpMove {
				continue
			}
			for _, ref := range op.Refs {
				locs, lerr := e.deps.Manifest.Index.Entries().GetBlobLocations(ref.BlobID)
				if lerr != nil {
					return res, lerr
				}
				// Block if any known location for this blob is retiring/deleted and no live replica exists.
				hasLive := false
				hasNonLive := false
				for _, loc := range locs {
					if loc.GCState == manifest.BlobGCLive {
						hasLive = true
					} else {
						hasNonLive = true
					}
				}
				if hasNonLive && !hasLive {
					blockedBlob = fmt.Sprintf("%x", ref.BlobID[:8])
					break
				}
			}
			if blockedBlob != "" {
				break
			}
		}

		if blockedBlob == "" {
			continue
		}

		_, herr := e.deps.Store.Head(ctx, rec.ReleaseTag, rec.AssetName)
		if herr == nil {
			// Already uploaded remotely before disconnect; reconcile locally and warn.
			if merr := e.deps.Manifest.MarkOutboxUploadedRemote(rec); merr != nil {
				return res, merr
			}
			return res, fmt.Errorf("%w: seq %d references retired/deleted blob %s (already uploaded remotely)", ErrOutboxBlobRetired, rec.Seq, blockedBlob)
		}
		if errors.Is(herr, storage.ErrNotFound) && recoverOutbox {
			if rerr := e.deps.Manifest.ReplaceOutboxWithNoop(ctx, rec.Seq); rerr != nil {
				return res, rerr
			}
			res.Warnings = append(res.Warnings, fmt.Sprintf("replaced outbox seq %d (retired blob %s) with OpNoop", rec.Seq, blockedBlob))
			continue
		}
		return res, fmt.Errorf("%w: seq %d references retired/deleted blob %s", ErrOutboxBlobRetired, rec.Seq, blockedBlob)
	}

	pushed, err := e.deps.Manifest.FlushOutbox(ctx)
	if err != nil {
		return res, err
	}
	res.EventsPushed = pushed
	return res, nil
}
