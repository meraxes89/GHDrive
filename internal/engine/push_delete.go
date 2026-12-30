package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/meraxes89/GHDrive/internal/manifest"
)

func (p *pushRun) runDeleteBarrier(ctx context.Context, committer *batchCommitter, deletePaths []string, deleteErr error) error {
	if !p.opts.DeleteRemote {
		return nil
	}
	switch {
	case deleteErr != nil:
		return deleteErr
	case p.opts.Budget.Tripped():
		p.res.Warnings = append(p.res.Warnings, "DeleteRemote aborted because --max-transfer was reached")
		return ErrMaxTransferReached
	case len(p.res.Errors) > 0:
		return fmt.Errorf("%w: upload errors occurred; refusing to delete remote files", ErrDeleteAborted)
	case ctx.Err() != nil:
		return ctx.Err()
	case len(deletePaths) == 0:
		return nil
	}

	ops := make([]manifest.EventOp, 0, len(deletePaths))
	backedUp := 0
	for _, path := range deletePaths {
		if p.opts.Backup.Enabled() {
			old, exists, gerr := p.eng.deps.Manifest.Index.Entries().Get(path)
			if gerr != nil {
				return gerr
			}
			if exists && old.Kind == manifest.KindFile {
				bp, berr := p.opts.Backup.BackupPath(path)
				if berr != nil {
					return berr
				}
				ops = append(ops, backupMoveOp(path, bp, old))
				backedUp++
				continue
			}
		}
		ops = append(ops, manifest.EventOp{Kind: manifest.OpDelete, Path: path})
	}
	if cerr := committer.add(ctx, commitUnit{ops: ops}); cerr != nil {
		return cerr
	}
	if ferr := committer.flush(ctx); ferr != nil {
		return ferr
	}
	p.res.FilesDeleted = len(deletePaths)
	p.res.FilesBackedUp += backedUp
	p.emit(ProgressEvent{Time: p.eng.now(), Phase: "delete", Message: fmt.Sprintf("deleted %d remote files", len(deletePaths))})
	return nil
}

func (p *pushRun) planRemoteDeletes(
	filter *Filter,
	scan ScanResult,
	seenLogical map[string]struct{},
) ([]string, error) {
	opts := p.opts
	if scan.HasScanError && !opts.AllowDeleteOnScanError {
		return nil, fmt.Errorf("%w: scan errors present; refusing DeleteRemote", ErrDeleteAborted)
	}
	if scan.RootExcluded {
		return nil, fmt.Errorf("%w: LocalRoot excluded by marker file; refusing DeleteRemote", ErrDeleteAborted)
	}
	if len(scan.Files) == 0 && !opts.AllowEmptyRootDelete {
		return nil, fmt.Errorf("%w: empty LocalRoot; refusing DeleteRemote", ErrDeleteAborted)
	}
	prefix := normalizeRemotePrefix(opts.RemotePrefix)
	all, err := p.eng.deps.Manifest.Index.Entries().ListAll(false)
	if err != nil {
		return nil, err
	}
	var toDelete []string
	for _, ent := range all {
		if ent.Kind != manifest.KindFile {
			continue
		}
		if prefix != "" && ent.Path != prefix && !strings.HasPrefix(ent.Path, prefix+"/") {
			continue
		}
		if opts.Backup.IsInBackupDir(ent.Path) {
			continue
		}
		if _, seen := seenLogical[ent.Path]; seen {
			continue
		}
		if !opts.DeleteExcluded {
			if _, excl := scan.ExcludedPaths[ent.Path]; excl {
				continue
			}
			if IsInExcludedDir(ent.Path, scan.ExcludedDirs, scan.RootExcluded) {
				continue
			}
			if !filter.MatchMeta(ent.Path, ent.Size, ent.ModTimeNS) {
				continue
			}
		}
		toDelete = append(toDelete, ent.Path)
	}
	maxDel := opts.MaxDelete
	if maxDel == 0 {
		maxDel = DefaultMaxDelete
	}
	if maxDel > 0 && len(toDelete) > maxDel {
		return nil, fmt.Errorf("%w: %d deletions exceed MaxDelete %d", ErrDeleteAborted, len(toDelete), maxDel)
	}
	return toDelete, nil
}
