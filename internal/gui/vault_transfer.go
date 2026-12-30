package gui

import (
	"context"
	"errors"
	"path"
	"strings"

	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/progress"
)

func (v *VaultService) SyncTransfer(
	ctx context.Context,
	src, dst Target,
	isMove bool,
	report func(progress.Snapshot, []progress.ActiveItem),
) (map[string]any, error) {
	if !v.readWrite {
		return nil, ErrReadOnly
	}
	v.mutateMu.Lock()
	defer v.mutateMu.Unlock()

	if src.IsVault && dst.IsVault {
		if err := v.syncBeforeMutate(ctx); err != nil {
			return nil, err
		}
		entries, err := v.idx.Entries().ListAll(false)
		if err != nil {
			return nil, err
		}
		srcPrefix := ""
		if src.Path != "" {
			srcPrefix = src.Path + "/"
		}
		var ops []manifest.EventOp
		for _, ent := range entries {
			if ent.Kind == manifest.KindTombstone {
				continue
			}
			if srcPrefix != "" && !strings.HasPrefix(ent.Path, srcPrefix) && ent.Path != src.Path {
				continue
			}
			rel := strings.TrimPrefix(ent.Path, srcPrefix)
			newPath := rel
			if ent.Path == src.Path {
				newPath = dst.Path
			} else if dst.Path != "" {
				newPath = path.Join(dst.Path, rel)
			}
			if isMove {
				ops = append(ops, manifest.EventOp{Kind: manifest.OpMove, OldPath: ent.Path, Path: newPath})
			} else {
				ops = append(ops, manifest.EventOp{
					Kind: manifest.OpPut, Path: newPath, EntryKind: ent.Kind,
					Size: ent.Size, Mode: ent.Mode, ModTimeNS: ent.ModTimeNS,
					ContentHash: ent.ContentHash, ChunkAlgo: ent.ChunkAlgo, Refs: ent.Refs,
				})
			}
		}
		if len(ops) == 0 {
			return map[string]any{"count": 0}, nil
		}
		if _, _, err := v.mgr.CommitBatch(ctx, ops); err != nil {
			return nil, err
		}
		v.InvalidateAboutCache()
		if v.bus != nil {
			v.bus.Publish(EventVaultMutated, map[string]any{"paths": []string{src.Path, dst.Path}})
		}
		return map[string]any{"count": len(ops)}, nil
	}

	if !src.IsVault && dst.IsVault {
		if isMove {
			return nil, errors.New("sync/move from local filesystem via HTTP is disabled")
		}
		absSrc, err := v.jail.Resolve(src.Path)
		if err != nil {
			return nil, err
		}
		res, err := v.eng.Push(ctx, engine.PushOptions{
			LocalRoot:    absSrc,
			RemotePrefix: dst.Path,
			SyncFirst:    engine.BoolPtr(true),
			OnProgress: func(ev engine.ProgressEvent) {
				report(progress.Snapshot{
					Phase: ev.Phase, BytesDone: ev.BytesDone, BytesTotal: ev.BytesTotal,
					FilesDone: ev.FilesDone, FilesTotal: ev.FilesTotal,
					ChecksDone: ev.ChecksDone, ChecksTotal: ev.ChecksTotal,
					ErrorsCount: ev.ErrorsCount,
				}, nil)
			},
		})
		v.InvalidateAboutCache()
		if err != nil {
			return nil, err
		}
		if v.bus != nil {
			v.bus.Publish(EventVaultMutated, map[string]any{"paths": []string{dst.Path}})
		}
		return map[string]any{"done": res.FilesDone, "bytes": res.BytesLogical}, nil
	}

	if src.IsVault && !dst.IsVault {
		absDst, err := v.jail.Resolve(dst.Path)
		if err != nil {
			return nil, err
		}
		res, err := v.eng.Pull(ctx, engine.PullOptions{
			RemotePrefix: src.Path,
			LocalRoot:    absDst,
			SyncFirst:    engine.BoolPtr(true),
			OnProgress: func(ev engine.ProgressEvent) {
				report(progress.Snapshot{
					Phase: ev.Phase, BytesDone: ev.BytesDone, BytesTotal: ev.BytesTotal,
					FilesDone: ev.FilesDone, FilesTotal: ev.FilesTotal,
					ChecksDone: ev.ChecksDone, ChecksTotal: ev.ChecksTotal,
					ErrorsCount: ev.ErrorsCount,
				}, nil)
			},
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"done": res.FilesDone, "bytes": res.BytesLogical}, nil
	}

	return nil, errors.New("local -> local transfers via HTTP are disabled")
}
