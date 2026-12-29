package engine

import (
	"fmt"
	"path"
	"strings"
	"unicode"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
)

// BackupConfig configures zero-copy remote backups for overwritten or deleted files.
type BackupConfig struct {
	Dir           string // Validated POSIX logical prefix (required if Suffix != "" || KeepExtension)
	Suffix        string // No '/', '\', '..', NUL, or control runes
	KeepExtension bool   // Splits extension on path.Base(rel) only when last '.' index > 0
}

// Enabled reports whether zero-copy backups are configured.
func (c BackupConfig) Enabled() bool {
	return c.Dir != ""
}

// ValidateBackupConfig enforces:
// - Suffix/KeepExtension require Dir
// - Dir valid via manifest.ValidateLogicalPath
// - Rejects Dir == remotePrefix or remotePrefix inside Dir
// - Rejects Dir inside non-empty remotePrefix (allows remotePrefix == "" by hard-excluding Dir/**)
// - Suffix contains no '/', '\', '..', NUL, or control runes.
func ValidateBackupConfig(cfg BackupConfig, remotePrefix string) error {
	if cfg.Dir == "" {
		if cfg.Suffix != "" || cfg.KeepExtension {
			return fmt.Errorf("%w: --suffix and --suffix-keep-extension require --backup-dir", ErrInvalidConfig)
		}
		return nil
	}
	dir := normalizeRemotePrefix(cfg.Dir)
	if dir == "" {
		return fmt.Errorf("%w: --backup-dir cannot be empty or vault root", ErrInvalidConfig)
	}
	if err := manifest.ValidateLogicalPath(dir); err != nil {
		return fmt.Errorf("%w: invalid --backup-dir %q: %v", ErrInvalidConfig, cfg.Dir, err)
	}
	if cfg.Suffix != "" {
		if err := validateBackupSuffix(cfg.Suffix); err != nil {
			return err
		}
	}
	prefix := normalizeRemotePrefix(remotePrefix)
	if prefix != "" {
		if dir == prefix {
			return fmt.Errorf("%w: --backup-dir %q cannot equal remote prefix %q", ErrInvalidConfig, dir, prefix)
		}
		if strings.HasPrefix(prefix, dir+"/") {
			return fmt.Errorf("%w: remote prefix %q cannot be inside --backup-dir %q", ErrInvalidConfig, prefix, dir)
		}
		if strings.HasPrefix(dir, prefix+"/") {
			return fmt.Errorf("%w: --backup-dir %q cannot be inside non-empty remote prefix %q", ErrInvalidConfig, dir, prefix)
		}
	}
	return nil
}

func validateBackupSuffix(s string) error {
	if strings.ContainsAny(s, "/\\\x00") || strings.Contains(s, "..") {
		return fmt.Errorf("%w: invalid --suffix %q (must not contain '/', '\\', '..', or NUL)", ErrInvalidConfig, s)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: invalid --suffix %q (control character not allowed)", ErrInvalidConfig, s)
		}
	}
	return nil
}

// IsInBackupDir reports whether logicalPath equals or lives under BackupConfig.Dir.
func (c BackupConfig) IsInBackupDir(logicalPath string) bool {
	if c.Dir == "" {
		return false
	}
	dir := normalizeRemotePrefix(c.Dir)
	return logicalPath == dir || strings.HasPrefix(logicalPath, dir+"/")
}

// BackupPath computes "<Dir>/<relPath><Suffix>" (or extension-preserving form)
// and validates the resulting logical path against S5 rules.
func (c BackupConfig) BackupPath(relPath string) (string, error) {
	dir := normalizeRemotePrefix(c.Dir)
	rel := strings.TrimPrefix(path.Clean("/"+relPath), "/")
	if dir == "" || rel == "" || rel == "." {
		return "", fmt.Errorf("%w: invalid backup path input dir=%q rel=%q", ErrInvalidConfig, c.Dir, relPath)
	}
	var tail string
	if c.KeepExtension && c.Suffix != "" {
		base := path.Base(rel)
		dirPart := path.Dir(rel)
		dot := strings.LastIndexByte(base, '.')
		var newBase string
		if dot > 0 {
			newBase = base[:dot] + c.Suffix + base[dot:]
		} else {
			newBase = base + c.Suffix
		}
		if dirPart == "." {
			tail = newBase
		} else {
			tail = dirPart + "/" + newBase
		}
	} else {
		tail = rel + c.Suffix
	}
	out := dir + "/" + tail
	if err := manifest.ValidateLogicalPath(out); err != nil {
		return "", fmt.Errorf("%w: backup path %q invalid: %v", ErrInvalidConfig, out, err)
	}
	return out, nil
}

// backupPutOp clones an existing live FileEntry into a zero-copy OpPut at backupPath.
func backupPutOp(backupPath string, old manifest.FileEntry) manifest.EventOp {
	refs := make([]pack.BlobRef, len(old.Refs))
	copy(refs, old.Refs)
	return manifest.EventOp{
		Kind:        manifest.OpPut,
		Path:        backupPath,
		EntryKind:   manifest.KindFile,
		Size:        old.Size,
		Mode:        old.Mode,
		ModTimeNS:   old.ModTimeNS,
		ContentHash: old.ContentHash,
		ChunkAlgo:   old.ChunkAlgo,
		Refs:        refs,
	}
}

// backupMoveOp builds a zero-copy OpMove from oldPath to backupPath for DeleteRemote.
func backupMoveOp(oldPath, backupPath string, old manifest.FileEntry) manifest.EventOp {
	refs := make([]pack.BlobRef, len(old.Refs))
	copy(refs, old.Refs)
	return manifest.EventOp{
		Kind:        manifest.OpMove,
		OldPath:     oldPath,
		Path:        backupPath,
		EntryKind:   manifest.KindFile,
		Size:        old.Size,
		Mode:        old.Mode,
		ModTimeNS:   old.ModTimeNS,
		ContentHash: old.ContentHash,
		ChunkAlgo:   old.ChunkAlgo,
		Refs:        refs,
	}
}
