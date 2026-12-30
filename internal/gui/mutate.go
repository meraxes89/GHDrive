package gui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/progress"
)

func (s *Server) requireReadWrite(w http.ResponseWriter) bool {
	if !s.cfg.ReadWrite {
		writeRCError(w, http.StatusForbidden, "server is running in read-only mode")
		return false
	}
	return true
}

func (s *Server) syncBeforeMutate(ctx context.Context) error {
	if s.deps.SyncGuarded != nil {
		return s.deps.SyncGuarded(ctx)
	}
	return nil
}

func (s *Server) rcMkdir(w http.ResponseWriter, r *http.Request, params map[string]any) {
	if !s.requireReadWrite(w) {
		return
	}
	tgt, err := ParseRCPath(paramString(params, "fs"), paramString(params, "remote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !tgt.IsVault {
		writeRCError(w, http.StatusForbidden, "local mkdir via HTTP is disabled")
		return
	}
	if tgt.Path == "" {
		writeRCJSON(w, http.StatusOK, map[string]any{})
		return
	}

	s.mutateMu.Lock()
	defer s.mutateMu.Unlock()
	if err := s.syncBeforeMutate(r.Context()); err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	op := manifest.EventOp{
		Kind:      manifest.OpPut,
		Path:      tgt.Path,
		EntryKind: manifest.KindDir,
		Mode:      0o755,
		ModTimeNS: time.Now().UTC().UnixNano(),
	}
	if _, _, err := s.deps.Manifest.CommitBatch(r.Context(), []manifest.EventOp{op}); err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.invalidateAboutCache()
	writeRCJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) rcDeleteFile(w http.ResponseWriter, r *http.Request, params map[string]any) {
	if !s.requireReadWrite(w) {
		return
	}
	tgt, err := ParseRCPath(paramString(params, "fs"), paramString(params, "remote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !tgt.IsVault {
		writeRCError(w, http.StatusForbidden, "local delete via HTTP is disabled")
		return
	}
	if tgt.Path == "" {
		writeRCError(w, http.StatusBadRequest, "refusing to delete vault root with deletefile")
		return
	}

	s.mutateMu.Lock()
	defer s.mutateMu.Unlock()
	if err := s.syncBeforeMutate(r.Context()); err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	ent, ok, err := s.deps.Index.Entries().Get(tgt.Path)
	if err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok || ent.Kind == manifest.KindTombstone {
		writeRCError(w, http.StatusNotFound, "file not found")
		return
	}
	if ent.Kind == manifest.KindDir {
		writeRCError(w, http.StatusBadRequest, "path is a directory (use operations/purge)")
		return
	}
	if _, _, err := s.deps.Manifest.CommitBatch(r.Context(), []manifest.EventOp{{
		Kind: manifest.OpDelete,
		Path: tgt.Path,
	}}); err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.invalidateAboutCache()
	writeRCJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) rcPurge(w http.ResponseWriter, r *http.Request, params map[string]any) {
	if !s.requireReadWrite(w) {
		return
	}
	tgt, err := ParseRCPath(paramString(params, "fs"), paramString(params, "remote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !tgt.IsVault {
		writeRCError(w, http.StatusForbidden, "local purge via HTTP is disabled")
		return
	}
	if tgt.Path == "" {
		writeRCError(w, http.StatusBadRequest, "refusing to purge vault root via HTTP")
		return
	}

	s.mutateMu.Lock()
	defer s.mutateMu.Unlock()
	if err := s.syncBeforeMutate(r.Context()); err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	entries, err := s.deps.Index.Entries().ListAll(false)
	if err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	prefixSlash := tgt.Path + "/"
	var ops []manifest.EventOp
	for _, ent := range entries {
		if ent.Kind == manifest.KindTombstone {
			continue
		}
		if ent.Path == tgt.Path || strings.HasPrefix(ent.Path, prefixSlash) {
			ops = append(ops, manifest.EventOp{
				Kind: manifest.OpDelete,
				Path: ent.Path,
			})
		}
	}
	if len(ops) == 0 {
		writeRCError(w, http.StatusNotFound, "path not found")
		return
	}
	if _, _, err := s.deps.Manifest.CommitBatch(r.Context(), ops); err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.invalidateAboutCache()
	writeRCJSON(w, http.StatusOK, map[string]any{"deleted": len(ops)})
}

func (s *Server) rcMoveFile(w http.ResponseWriter, r *http.Request, params map[string]any) {
	if !s.requireReadWrite(w) {
		return
	}
	src, err := ParseRCPath(paramString(params, "srcFs"), paramString(params, "srcRemote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	dst, err := ParseRCPath(paramString(params, "dstFs"), paramString(params, "dstRemote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !src.IsVault || !dst.IsVault {
		writeRCError(w, http.StatusForbidden, "movefile via HTTP is restricted to ghdrive: -> ghdrive:")
		return
	}
	if src.Path == "" || dst.Path == "" {
		writeRCError(w, http.StatusBadRequest, "srcRemote and dstRemote are required")
		return
	}

	run := func(ctx context.Context) (map[string]any, error) {
		s.mutateMu.Lock()
		defer s.mutateMu.Unlock()
		if err := s.syncBeforeMutate(ctx); err != nil {
			return nil, err
		}
		if _, _, err := s.deps.Manifest.CommitBatch(ctx, []manifest.EventOp{{
			Kind:    manifest.OpMove,
			OldPath: src.Path,
			Path:    dst.Path,
		}}); err != nil {
			return nil, err
		}
		s.invalidateAboutCache()
		return map[string]any{"moved": true}, nil
	}

	if paramBool(params, "_async") {
		id, err := s.jobs.Start(r.Context(), func(ctx context.Context, _ int64, _ string, _ func(progress.Snapshot, []progress.ActiveItem)) (map[string]any, error) {
			return run(ctx)
		})
		if err != nil {
			writeRCError(w, http.StatusTooManyRequests, err.Error())
			return
		}
		writeRCJSON(w, http.StatusOK, map[string]any{"jobid": id})
		return
	}
	out, err := run(r.Context())
	if err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeRCJSON(w, http.StatusOK, out)
}

func (s *Server) rcCopyFile(w http.ResponseWriter, r *http.Request, params map[string]any) {
	if !s.requireReadWrite(w) {
		return
	}
	src, err := ParseRCPath(paramString(params, "srcFs"), paramString(params, "srcRemote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	dst, err := ParseRCPath(paramString(params, "dstFs"), paramString(params, "dstRemote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !src.IsVault || !dst.IsVault {
		writeRCError(w, http.StatusForbidden, "copyfile via HTTP is restricted to ghdrive: -> ghdrive: (use upload/download for local files)")
		return
	}
	if src.Path == "" || dst.Path == "" {
		writeRCError(w, http.StatusBadRequest, "srcRemote and dstRemote are required")
		return
	}

	run := func(ctx context.Context) (map[string]any, error) {
		s.mutateMu.Lock()
		defer s.mutateMu.Unlock()
		if err := s.syncBeforeMutate(ctx); err != nil {
			return nil, err
		}
		ent, ok, err := s.deps.Index.Entries().Get(src.Path)
		if err != nil {
			return nil, err
		}
		if !ok || ent.Kind != manifest.KindFile {
			return nil, fmt.Errorf("source file not found: %s", src.Path)
		}
		// Zero-copy manifest clone referencing existing encrypted blobs!
		op := manifest.EventOp{
			Kind:        manifest.OpPut,
			Path:        dst.Path,
			EntryKind:   manifest.KindFile,
			Size:        ent.Size,
			Mode:        ent.Mode,
			ModTimeNS:   ent.ModTimeNS,
			ContentHash: ent.ContentHash,
			ChunkAlgo:   ent.ChunkAlgo,
			Refs:        ent.Refs,
		}
		if _, _, err := s.deps.Manifest.CommitBatch(ctx, []manifest.EventOp{op}); err != nil {
			return nil, err
		}
		s.invalidateAboutCache()
		return map[string]any{"copied": true}, nil
	}

	if paramBool(params, "_async") {
		id, err := s.jobs.Start(r.Context(), func(ctx context.Context, _ int64, _ string, _ func(progress.Snapshot, []progress.ActiveItem)) (map[string]any, error) {
			return run(ctx)
		})
		if err != nil {
			writeRCError(w, http.StatusTooManyRequests, err.Error())
			return
		}
		writeRCJSON(w, http.StatusOK, map[string]any{"jobid": id})
		return
	}
	out, err := run(r.Context())
	if err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeRCJSON(w, http.StatusOK, out)
}

func (s *Server) rcSyncTransfer(w http.ResponseWriter, r *http.Request, params map[string]any, isMove bool) {
	if !s.requireReadWrite(w) {
		return
	}
	src, err := ParseRCPath(paramString(params, "srcFs"), "")
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	dst, err := ParseRCPath(paramString(params, "dstFs"), "")
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}

	run := func(ctx context.Context, jobID int64, group string, report func(progress.Snapshot, []progress.ActiveItem)) (map[string]any, error) {
		s.mutateMu.Lock()
		defer s.mutateMu.Unlock()

		// Vault -> Vault copy/move (zero re-upload!).
		if src.IsVault && dst.IsVault {
			if err := s.syncBeforeMutate(ctx); err != nil {
				return nil, err
			}
			entries, err := s.deps.Index.Entries().ListAll(false)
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
			if _, _, err := s.deps.Manifest.CommitBatch(ctx, ops); err != nil {
				return nil, err
			}
			s.invalidateAboutCache()
			return map[string]any{"count": len(ops)}, nil
		}

		// Local (jailed) -> Vault push.
		if !src.IsVault && dst.IsVault {
			if isMove {
				return nil, errors.New("sync/move from local filesystem via HTTP is disabled")
			}
			absSrc, err := s.jail.Resolve(src.Path)
			if err != nil {
				return nil, err
			}
			res, err := s.deps.Engine.Push(ctx, engine.PushOptions{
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
			s.invalidateAboutCache()
			if err != nil {
				return nil, err
			}
			return map[string]any{"done": res.FilesDone, "bytes": res.BytesLogical}, nil
		}

		// Vault -> Local (jailed) pull.
		if src.IsVault && !dst.IsVault {
			absDst, err := s.jail.Resolve(dst.Path)
			if err != nil {
				return nil, err
			}
			res, err := s.deps.Engine.Pull(ctx, engine.PullOptions{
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

	if paramBool(params, "_async") {
		id, err := s.jobs.Start(r.Context(), run)
		if err != nil {
			writeRCError(w, http.StatusTooManyRequests, err.Error())
			return
		}
		writeRCJSON(w, http.StatusOK, map[string]any{"jobid": id})
		return
	}
	out, err := run(r.Context(), 0, "", func(progress.Snapshot, []progress.ActiveItem) {})
	if err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeRCJSON(w, http.StatusOK, out)
}
