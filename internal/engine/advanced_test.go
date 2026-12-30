package engine

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBackupDir_ValidationAndPaths(t *testing.T) {
	// --suffix without --backup-dir must fail.
	if err := ValidateBackupConfig(BackupConfig{Suffix: ".old"}, ""); err == nil {
		t.Fatal("expected error for --suffix without --backup-dir")
	}
	if err := ValidateBackupConfig(BackupConfig{KeepExtension: true}, ""); err == nil {
		t.Fatal("expected error for --suffix-keep-extension without --backup-dir")
	}
	// Unsafe suffix rejected.
	if err := ValidateBackupConfig(BackupConfig{Dir: "_bak", Suffix: "../bad"}, ""); err == nil {
		t.Fatal("expected error for traversal suffix")
	}
	// Overlap with remote prefix rejected.
	if err := ValidateBackupConfig(BackupConfig{Dir: "docs"}, "docs"); err == nil {
		t.Fatal("expected error for Dir == prefix")
	}
	if err := ValidateBackupConfig(BackupConfig{Dir: "docs"}, "docs/sub"); err == nil {
		t.Fatal("expected error for prefix inside Dir")
	}
	if err := ValidateBackupConfig(BackupConfig{Dir: "docs/bak"}, "docs"); err == nil {
		t.Fatal("expected error for Dir inside non-empty prefix")
	}

	// Extension-preserving suffix handles dotfiles and nested paths cleanly.
	bc := BackupConfig{Dir: "_bak", Suffix: ".old", KeepExtension: true}
	got, err := bc.BackupPath("docs/report.pdf")
	if err != nil || got != "_bak/docs/report.old.pdf" {
		t.Fatalf("got %q err=%v, want _bak/docs/report.old.pdf", got, err)
	}
	got, err = bc.BackupPath("dir.v1/.hidden")
	if err != nil || got != "_bak/dir.v1/.hidden.old" {
		t.Fatalf("got %q err=%v, want _bak/dir.v1/.hidden.old", got, err)
	}
}

func TestBackupDir_OverwriteAndDeleteZeroCopy(t *testing.T) {
	env := newTestEnv(t, "dev1", nil)
	ctx := context.Background()
	src := t.TempDir()

	writeTestFile(t, filepath.Join(src, "docs", "a.txt"), []byte("version-1"))
	writeTestFile(t, filepath.Join(src, "docs", "b.txt"), []byte("keep-me"))
	res1, err := env.eng.Push(ctx, PushOptions{LocalRoot: src, SyncFirst: BoolPtr(false)})
	if err != nil {
		t.Fatalf("push 1: %v", err)
	}
	entA1, ok, _ := env.idx.Entries().Get("docs/a.txt")
	if !ok {
		t.Fatal("docs/a.txt missing after push 1")
	}

	// Overwrite docs/a.txt and delete docs/b.txt with --backup-dir _bak --suffix .old.
	// Ensure mtime differs so checker triggers transfer.
	time.Sleep(10 * time.Millisecond)
	writeTestFile(t, filepath.Join(src, "docs", "a.txt"), []byte("version-2-updated"))
	if err := os.Remove(filepath.Join(src, "docs", "b.txt")); err != nil {
		t.Fatal(err)
	}
	res2, err := env.eng.Push(ctx, PushOptions{
		LocalRoot:      src,
		SyncFirst:      BoolPtr(false),
		DeleteRemote:   true,
		DeleteExcluded: true, // must still protect _bak/**
		Backup:         BackupConfig{Dir: "_bak", Suffix: ".old"},
	})
	if err != nil {
		t.Fatalf("push 2: %v", err)
	}
	if res2.FilesBackedUp != 2 {
		t.Fatalf("FilesBackedUp=%d want 2 (1 overwrite + 1 delete)", res2.FilesBackedUp)
	}
	// Only 1 new blob should have been uploaded (for version-2-updated); backups are zero-copy.
	if res2.BlobsUploaded != res1.BlobsUploaded {
		if res2.BlobsUploaded != 1 {
			t.Fatalf("expected 1 new blob uploaded on overwrite+delete backup, got %d", res2.BlobsUploaded)
		}
	}

	bakA, ok, _ := env.idx.Entries().Get("_bak/docs/a.txt.old")
	if !ok || bakA.ContentHash != entA1.ContentHash {
		t.Fatalf("_bak/docs/a.txt.old missing or hash mismatch (ok=%v)", ok)
	}
	if _, ok, _ := env.idx.Entries().Get("_bak/docs/b.txt.old"); !ok {
		t.Fatal("_bak/docs/b.txt.old missing after DeleteRemote backup")
	}

	// Third push with --delete --delete-excluded must NEVER wipe _bak/**.
	if _, err := env.eng.Push(ctx, PushOptions{
		LocalRoot:      src,
		SyncFirst:      BoolPtr(false),
		DeleteRemote:   true,
		DeleteExcluded: true,
		Backup:         BackupConfig{Dir: "_bak", Suffix: ".old"},
	}); err != nil {
		t.Fatalf("push 3: %v", err)
	}
	if _, ok, _ := env.idx.Entries().Get("_bak/docs/a.txt.old"); !ok {
		t.Fatal("_bak/docs/a.txt.old was wiped by --delete --delete-excluded!")
	}
}

func TestFilter_CaseSensitiveAgeAndMaxSizeZero(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	dMonth, err := ParseAge("1M", now)
	if err != nil {
		t.Fatalf("ParseAge 1M: %v", err)
	}
	dMin, err := ParseAge("1m", now)
	if err != nil {
		t.Fatalf("ParseAge 1m: %v", err)
	}
	if dMonth != 30*24*time.Hour {
		t.Fatalf("1M = %v, want 720h", dMonth)
	}
	if dMin != time.Minute {
		t.Fatalf("1m = %v, want 1m", dMin)
	}
	if _, err := ParseAge("-5d", now); err == nil {
		t.Fatal("expected error for negative age")
	}

	// --max-size 0 matches only 0-byte files.
	fc := DefaultFilterConfig()
	fc.MaxSize = 0
	fc.Now = now
	f, err := NewFilterFromConfig(fc, now)
	if err != nil {
		t.Fatalf("NewFilterFromConfig: %v", err)
	}
	if !f.MatchMeta("empty.txt", 0, now.UnixNano()) {
		t.Fatal("expected 0-byte file to match --max-size 0")
	}
	if f.MatchMeta("nonempty.txt", 1, now.UnixNano()) {
		t.Fatal("expected 1-byte file to be excluded by --max-size 0")
	}

	// Reject bad exclude-if-present markers.
	if err := ValidateExcludeIfPresent([]string{"dir/.nobackup"}); err == nil {
		t.Fatal("expected error for marker containing '/'")
	}
}

func TestCheckDiff_DetectsBitRotOffline(t *testing.T) {
	env := newTestEnv(t, "dev1", nil)
	ctx := context.Background()
	src := t.TempDir()

	p := filepath.Join(src, "photo.jpg")
	writeTestFile(t, p, []byte("hello-world-data"))
	if _, err := env.eng.Push(ctx, PushOptions{LocalRoot: src, SyncFirst: BoolPtr(false)}); err != nil {
		t.Fatalf("push: %v", err)
	}

	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	origMod := info.ModTime()

	// Flip 1 byte while preserving exact size and mtime.
	writeTestFile(t, p, []byte("hello-world-datA"))
	if err := os.Chtimes(p, origMod, origMod); err != nil {
		t.Fatal(err)
	}

	ek, err := env.kr.Current()
	if err != nil {
		t.Fatal(err)
	}

	// Default CheckModeHash catches silent bit-rot.
	rep, err := CheckDiff(ctx, env.idx, CheckDiffOptions{
		LocalRoot: src,
		Mode:      CheckModeHash,
		HashKey:   ek.HashKey,
	})
	if err != nil {
		t.Fatalf("CheckDiff hash: %v", err)
	}
	if len(rep.Differ) != 1 || rep.Differ[0] != "photo.jpg" {
		t.Fatalf("expected photo.jpg in Differ, got %+v", rep)
	}

	// CheckModeFast trusts size+mtime and reports match.
	repFast, err := CheckDiff(ctx, env.idx, CheckDiffOptions{
		LocalRoot: src,
		Mode:      CheckModeFast,
	})
	if err != nil {
		t.Fatalf("CheckDiff fast: %v", err)
	}
	if len(repFast.Match) != 1 || repFast.HasDiffs() {
		t.Fatalf("expected fast mode to match, got %+v", repFast)
	}
}

func TestRemoteFile_OpenFileSeekAndFrameCacheClose(t *testing.T) {
	env := newTestEnv(t, "dev1", nil)
	ctx := context.Background()
	src := t.TempDir()

	payload := bytes.Repeat([]byte("0123456789ABCDEF"), 4096) // 64 KiB
	writeTestFile(t, filepath.Join(src, "stream.bin"), payload)
	if _, err := env.eng.Push(ctx, PushOptions{LocalRoot: src, SyncFirst: BoolPtr(false)}); err != nil {
		t.Fatalf("push: %v", err)
	}

	cache := NewFrameCache(4 * 1024 * 1024)
	rf, err := env.eng.OpenFile(ctx, "stream.bin", cache)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	defer rf.Close()

	// Seek into the middle and read 32 bytes.
	if _, err := rf.Seek(1000, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	buf := make([]byte, 32)
	n, err := io.ReadFull(rf, buf)
	if err != nil || n != 32 {
		t.Fatalf("ReadFull n=%d err=%v", n, err)
	}
	if !bytes.Equal(buf, payload[1000:1032]) {
		t.Fatalf("seeked read mismatch: got %q want %q", buf, payload[1000:1032])
	}

	// Verify Close zeroes cached plaintext bytes.
	cache.mu.Lock()
	var cachedSlice []byte
	for _, ent := range cache.entries {
		cachedSlice = ent.data
		break
	}
	cache.mu.Unlock()
	if len(cachedSlice) == 0 {
		t.Fatal("expected frame to be cached after read")
	}
	cache.Close()
	for i, b := range cachedSlice {
		if b != 0 {
			t.Fatalf("cached plaintext byte %d not zeroed after Close (got 0x%02x)", i, b)
		}
	}
}
