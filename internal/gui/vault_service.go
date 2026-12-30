package gui

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/meraxes89/GHDrive/internal/manifest"
)

var (
	ErrReadOnly       = errors.New("server is running in read-only mode")
	ErrForbiddenScope = errors.New("operation is restricted to ghdrive: remote")
	ErrNotFound       = errors.New("not found")
	ErrInvalidArg     = errors.New("invalid argument")
)

type rcListItem struct {
	Path     string `json:"Path"`
	Name     string `json:"Name"`
	Size     int64  `json:"Size"`
	MimeType string `json:"MimeType,omitempty"`
	ModTime  string `json:"ModTime"`
	IsDir    bool   `json:"IsDir"`
}

// VaultService is the HTTP-free domain facade shared by /rc/* and future /api/*
// routes. It owns mutation serialization (mutateMu), SyncGuarded calls, about
// caching, and publishes EventVaultMutated notifications on EventBus.
type VaultService struct {
	eng         *engine.Engine
	mgr         *manifest.Manager
	idx         *manifest.Index
	jail        *LocalJail
	syncGuarded func(ctx context.Context) error
	bus         *EventBus
	readWrite   bool

	mutateMu  sync.Mutex
	aboutMu   sync.Mutex
	aboutAt   time.Time
	aboutUsed int64
}

func newVaultService(cfg Config, deps Deps, jail *LocalJail, bus *EventBus) *VaultService {
	return &VaultService{
		eng:         deps.Engine,
		mgr:         deps.Manifest,
		idx:         deps.Index,
		jail:        jail,
		syncGuarded: deps.SyncGuarded,
		bus:         bus,
		readWrite:   cfg.ReadWrite,
	}
}

func (v *VaultService) InvalidateAboutCache() {
	v.aboutMu.Lock()
	v.aboutAt = time.Time{}
	v.aboutMu.Unlock()
}

func (v *VaultService) syncBeforeMutate(ctx context.Context) error {
	if v.syncGuarded != nil {
		return v.syncGuarded(ctx)
	}
	return nil
}

// Mutate serializes a vault write operation under mutateMu, runs SyncGuarded
// first, invalidates the about cache, and publishes affected parent paths.
func (v *VaultService) Mutate(ctx context.Context, fn func(context.Context) ([]string, error)) error {
	if !v.readWrite {
		return ErrReadOnly
	}
	v.mutateMu.Lock()
	defer v.mutateMu.Unlock()
	if err := v.syncBeforeMutate(ctx); err != nil {
		return err
	}
	affected, err := fn(ctx)
	if err != nil {
		return err
	}
	v.InvalidateAboutCache()
	if v.bus != nil && len(affected) > 0 {
		v.bus.Publish(EventVaultMutated, map[string]any{"paths": affected})
	}
	return nil
}

func (v *VaultService) About() (int64, error) {
	v.aboutMu.Lock()
	if !v.aboutAt.IsZero() && time.Since(v.aboutAt) < 5*time.Second {
		used := v.aboutUsed
		v.aboutMu.Unlock()
		return used, nil
	}
	v.aboutMu.Unlock()

	entries, err := v.idx.Entries().ListAll(false)
	if err != nil {
		return 0, err
	}
	var used int64
	for _, ent := range entries {
		if ent.Kind == manifest.KindFile {
			used += ent.Size
		}
	}
	v.aboutMu.Lock()
	v.aboutUsed = used
	v.aboutAt = time.Now()
	v.aboutMu.Unlock()
	return used, nil
}

func (v *VaultService) List(tgt Target) ([]rcListItem, error) {
	if !tgt.IsVault {
		return v.listLocal(tgt.Path)
	}
	return v.listVaultChildren(tgt.Path)
}

func (v *VaultService) Stat(tgt Target) (rcListItem, error) {
	if !tgt.IsVault {
		abs, err := v.jail.Resolve(tgt.Path)
		if err != nil {
			return rcListItem{}, fmt.Errorf("%w: %v", ErrForbiddenScope, err)
		}
		info, err := os.Lstat(abs)
		if err != nil {
			return rcListItem{}, fmt.Errorf("%w: %v", ErrNotFound, err)
		}
		return rcListItem{
			Path:    filepath.ToSlash(tgt.Path),
			Name:    info.Name(),
			Size:    info.Size(),
			ModTime: info.ModTime().UTC().Format(time.RFC3339Nano),
			IsDir:   info.IsDir(),
		}, nil
	}
	if tgt.Path == "" {
		return rcListItem{Path: "", Name: "", Size: 0, ModTime: time.Unix(0, 0).UTC().Format(time.RFC3339), IsDir: true}, nil
	}
	ent, ok, err := v.idx.Entries().Get(tgt.Path)
	if err != nil {
		return rcListItem{}, err
	}
	if !ok || ent.Kind == manifest.KindTombstone {
		return rcListItem{}, ErrNotFound
	}
	mt := ""
	if ent.Kind == manifest.KindFile {
		mt = mime.TypeByExtension(strings.ToLower(path.Ext(ent.Path)))
	}
	return rcListItem{
		Path:     ent.Path,
		Name:     path.Base(ent.Path),
		Size:     ent.Size,
		MimeType: mt,
		ModTime:  time.Unix(0, ent.ModTimeNS).UTC().Format(time.RFC3339Nano),
		IsDir:    ent.Kind == manifest.KindDir,
	}, nil
}

func (v *VaultService) listVaultChildren(logicalDir string) ([]rcListItem, error) {
	var entries []manifest.FileEntry
	var err error
	if logicalDir == "" {
		entries, err = v.idx.Entries().ListAll(false)
	} else {
		entries, err = v.idx.Entries().ListLiveChildren(logicalDir)
	}
	if err != nil {
		return nil, err
	}
	prefixSlash := ""
	if logicalDir != "" {
		prefixSlash = logicalDir + "/"
	}
	seen := make(map[string]rcListItem)
	for _, ent := range entries {
		if ent.Kind == manifest.KindTombstone {
			continue
		}
		if prefixSlash != "" && !strings.HasPrefix(ent.Path, prefixSlash) {
			continue
		}
		rem := strings.TrimPrefix(ent.Path, prefixSlash)
		if rem == "" {
			continue
		}
		if slash := strings.IndexByte(rem, '/'); slash >= 0 {
			dirName := rem[:slash]
			if existing, ok := seen[dirName]; !ok || !existing.IsDir {
				full := dirName
				if logicalDir != "" {
					full = logicalDir + "/" + dirName
				}
				seen[dirName] = rcListItem{
					Path:    full,
					Name:    dirName,
					Size:    0,
					ModTime: time.Unix(0, ent.ModTimeNS).UTC().Format(time.RFC3339Nano),
					IsDir:   true,
				}
			}
			continue
		}
		full := rem
		if logicalDir != "" {
			full = logicalDir + "/" + rem
		}
		if ent.Kind == manifest.KindDir {
			seen[rem] = rcListItem{
				Path:    full,
				Name:    rem,
				Size:    0,
				ModTime: time.Unix(0, ent.ModTimeNS).UTC().Format(time.RFC3339Nano),
				IsDir:   true,
			}
		} else {
			seen[rem] = rcListItem{
				Path:     full,
				Name:     rem,
				Size:     ent.Size,
				MimeType: mime.TypeByExtension(strings.ToLower(path.Ext(rem))),
				ModTime:  time.Unix(0, ent.ModTimeNS).UTC().Format(time.RFC3339Nano),
				IsDir:    false,
			}
		}
	}
	out := make([]rcListItem, 0, len(seen))
	for _, it := range seen {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (v *VaultService) listLocal(rawPath string) ([]rcListItem, error) {
	abs, err := v.jail.Resolve(rawPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrForbiddenScope, err)
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	out := make([]rcListItem, 0, len(des))
	for _, de := range des {
		info, err := de.Info()
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		out = append(out, rcListItem{
			Path:    filepath.ToSlash(filepath.Join(rawPath, de.Name())),
			Name:    de.Name(),
			Size:    info.Size(),
			ModTime: info.ModTime().UTC().Format(time.RFC3339Nano),
			IsDir:   de.IsDir(),
		})
	}
	return out, nil
}

func (v *VaultService) Mkdir(ctx context.Context, logicalPath string) error {
	if logicalPath == "" {
		return nil
	}
	return v.Mutate(ctx, func(ctx context.Context) ([]string, error) {
		op := manifest.EventOp{
			Kind:      manifest.OpPut,
			Path:      logicalPath,
			EntryKind: manifest.KindDir,
			Mode:      0o755,
			ModTimeNS: time.Now().UTC().UnixNano(),
		}
		if _, _, err := v.mgr.CommitBatch(ctx, []manifest.EventOp{op}); err != nil {
			return nil, err
		}
		parent, _ := manifest.SplitParentName(logicalPath)
		return []string{parent}, nil
	})
}

func (v *VaultService) DeleteFile(ctx context.Context, logicalPath string) error {
	if logicalPath == "" {
		return fmt.Errorf("%w: refusing to delete vault root with deletefile", ErrInvalidArg)
	}
	return v.Mutate(ctx, func(ctx context.Context) ([]string, error) {
		ent, ok, err := v.idx.Entries().Get(logicalPath)
		if err != nil {
			return nil, err
		}
		if !ok || ent.Kind == manifest.KindTombstone {
			return nil, fmt.Errorf("%w: file not found", ErrNotFound)
		}
		if ent.Kind == manifest.KindDir {
			return nil, fmt.Errorf("%w: path is a directory (use operations/purge)", ErrInvalidArg)
		}
		if _, _, err := v.mgr.CommitBatch(ctx, []manifest.EventOp{{
			Kind: manifest.OpDelete,
			Path: logicalPath,
		}}); err != nil {
			return nil, err
		}
		parent, _ := manifest.SplitParentName(logicalPath)
		return []string{parent}, nil
	})
}

func (v *VaultService) Purge(ctx context.Context, logicalPath string) (int, error) {
	if logicalPath == "" {
		return 0, fmt.Errorf("%w: refusing to purge vault root via HTTP", ErrInvalidArg)
	}
	var deleted int
	err := v.Mutate(ctx, func(ctx context.Context) ([]string, error) {
		entries, err := v.idx.Entries().ListAll(false)
		if err != nil {
			return nil, err
		}
		prefixSlash := logicalPath + "/"
		var ops []manifest.EventOp
		for _, ent := range entries {
			if ent.Kind == manifest.KindTombstone {
				continue
			}
			if ent.Path == logicalPath || strings.HasPrefix(ent.Path, prefixSlash) {
				ops = append(ops, manifest.EventOp{Kind: manifest.OpDelete, Path: ent.Path})
			}
		}
		if len(ops) == 0 {
			return nil, fmt.Errorf("%w: path not found", ErrNotFound)
		}
		if _, _, err := v.mgr.CommitBatch(ctx, ops); err != nil {
			return nil, err
		}
		deleted = len(ops)
		parent, _ := manifest.SplitParentName(logicalPath)
		return []string{parent}, nil
	})
	return deleted, err
}

func (v *VaultService) MoveFile(ctx context.Context, srcPath, dstPath string) error {
	return v.Mutate(ctx, func(ctx context.Context) ([]string, error) {
		if _, _, err := v.mgr.CommitBatch(ctx, []manifest.EventOp{{
			Kind:    manifest.OpMove,
			OldPath: srcPath,
			Path:    dstPath,
		}}); err != nil {
			return nil, err
		}
		sp, _ := manifest.SplitParentName(srcPath)
		dp, _ := manifest.SplitParentName(dstPath)
		return []string{sp, dp}, nil
	})
}

func (v *VaultService) CopyFile(ctx context.Context, srcPath, dstPath string) error {
	return v.Mutate(ctx, func(ctx context.Context) ([]string, error) {
		ent, ok, err := v.idx.Entries().Get(srcPath)
		if err != nil {
			return nil, err
		}
		if !ok || ent.Kind != manifest.KindFile {
			return nil, fmt.Errorf("source file not found: %s", srcPath)
		}
		op := manifest.EventOp{
			Kind:        manifest.OpPut,
			Path:        dstPath,
			EntryKind:   manifest.KindFile,
			Size:        ent.Size,
			Mode:        ent.Mode,
			ModTimeNS:   ent.ModTimeNS,
			ContentHash: ent.ContentHash,
			ChunkAlgo:   ent.ChunkAlgo,
			Refs:        ent.Refs,
		}
		if _, _, err := v.mgr.CommitBatch(ctx, []manifest.EventOp{op}); err != nil {
			return nil, err
		}
		dp, _ := manifest.SplitParentName(dstPath)
		return []string{dp}, nil
	})
}

func (v *VaultService) Sync(ctx context.Context) (bool, error) {
	if v.syncGuarded == nil {
		return false, nil
	}
	v.mutateMu.Lock()
	defer v.mutateMu.Unlock()
	err := v.syncGuarded(ctx)
	v.InvalidateAboutCache()
	if err == nil && v.bus != nil {
		v.bus.Publish(EventVaultMutated, map[string]any{"paths": []string{""}})
	}
	return true, err
}
