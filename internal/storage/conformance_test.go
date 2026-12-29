package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
)

// RunConformanceSuite verifies that any BlobStore implementation satisfies all
// frozen S3 contracts.
func RunConformanceSuite(t *testing.T, newStore func(t *testing.T) BlobStore) {
	t.Helper()
	ctx := context.Background()

	t.Run("VerifyAccessAndEnsureVolume", func(t *testing.T) {
		s := newStore(t)
		defer s.Close()

		if err := s.VerifyAccess(ctx); err != nil {
			t.Fatalf("VerifyAccess: %v", err)
		}
		v1, err := s.EnsureVolume(ctx, "vol-dev1-00001")
		if err != nil {
			t.Fatalf("EnsureVolume 1: %v", err)
		}
		v2, err := s.EnsureVolume(ctx, "vol-dev1-00001")
		if err != nil {
			t.Fatalf("EnsureVolume 2 (idempotent): %v", err)
		}
		if v1.Tag != v2.Tag || v1.ID != v2.ID {
			t.Fatalf("idempotent EnsureVolume mismatch: %+v vs %+v", v1, v2)
		}

		_, err = s.EnsureVolume(ctx, "meta-00001")
		if err != nil {
			t.Fatalf("EnsureVolume meta: %v", err)
		}
		vols, err := s.ListVolumes(ctx, "vol-")
		if err != nil {
			t.Fatalf("ListVolumes: %v", err)
		}
		if len(vols) != 1 || vols[0].Tag != "vol-dev1-00001" {
			t.Fatalf("unexpected filtered ListVolumes: %+v", vols)
		}
	})

	t.Run("PutGetHeadDeleteAndImmutability", func(t *testing.T) {
		s := newStore(t)
		defer s.Close()

		if _, err := s.EnsureVolume(ctx, "vol-1"); err != nil {
			t.Fatal(err)
		}
		payload := []byte("hello encrypted github releases storage")
		ai, err := s.Put(ctx, "vol-1", "c_abc123.enc", bytes.NewReader(payload), PutOptions{Size: int64(len(payload))})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		if ai.Size != int64(len(payload)) || ai.Name != "c_abc123.enc" {
			t.Fatalf("unexpected AssetInfo: %+v", ai)
		}

		// Second Put with same name must return *AlreadyExistsError wrapping ErrAlreadyExists.
		_, err = s.Put(ctx, "vol-1", "c_abc123.enc", bytes.NewReader([]byte("other")), PutOptions{Size: 5})
		var aee *AlreadyExistsError
		if !errors.Is(err, ErrAlreadyExists) || !errors.As(err, &aee) {
			t.Fatalf("expected AlreadyExistsError, got %v", err)
		}
		if aee.Existing.Size != int64(len(payload)) {
			t.Fatalf("Existing.Size = %d, want %d", aee.Existing.Size, len(payload))
		}

		head, err := s.Head(ctx, "vol-1", "c_abc123.enc")
		if err != nil || head.Size != int64(len(payload)) {
			t.Fatalf("Head: %+v err=%v", head, err)
		}

		rc, gotInfo, err := s.Get(ctx, "vol-1", "c_abc123.enc")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(got, payload) || gotInfo.Size != int64(len(payload)) {
			t.Fatalf("Get mismatch: len=%d err=%v", len(got), err)
		}

		// DeleteVolume must fail while asset exists.
		if err := s.DeleteVolume(ctx, "vol-1"); !errors.Is(err, ErrVolumeNotEmpty) {
			t.Fatalf("DeleteVolume non-empty expected ErrVolumeNotEmpty, got %v", err)
		}

		if err := s.Delete(ctx, "vol-1", "c_abc123.enc"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if err := s.Delete(ctx, "vol-1", "c_abc123.enc"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("second Delete expected ErrNotFound, got %v", err)
		}
		if err := s.DeleteVolume(ctx, "vol-1"); err != nil {
			t.Fatalf("DeleteVolume empty: %v", err)
		}
		if err := s.DeleteVolume(ctx, "vol-1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("second DeleteVolume expected ErrNotFound, got %v", err)
		}
	})

	t.Run("GetRangeExactAndClamped", func(t *testing.T) {
		s := newStore(t)
		defer s.Close()

		if _, err := s.EnsureVolume(ctx, "vol-r"); err != nil {
			t.Fatal(err)
		}
		payload := []byte("0123456789abcdef") // 16 bytes
		if _, err := s.Put(ctx, "vol-r", "blob.enc", bytes.NewReader(payload), PutOptions{Size: int64(len(payload))}); err != nil {
			t.Fatal(err)
		}

		rc, ri, err := s.GetRange(ctx, "vol-r", "blob.enc", 4, 9)
		if err != nil {
			t.Fatalf("GetRange: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != "456789" || ri.Start != 4 || ri.End != 9 || ri.Length != 6 {
			t.Fatalf("unexpected range result: %q %+v", got, ri)
		}

		// End beyond EOF must clamp cleanly.
		rc2, ri2, err := s.GetRange(ctx, "vol-r", "blob.enc", 12, 999)
		if err != nil {
			t.Fatalf("GetRange clamp: %v", err)
		}
		got2, _ := io.ReadAll(rc2)
		_ = rc2.Close()
		if string(got2) != "cdef" || ri2.Start != 12 || ri2.End != 15 || ri2.Length != 4 {
			t.Fatalf("unexpected clamped range: %q %+v", got2, ri2)
		}

		// Start >= size must return ErrRangeNotSatisfiable.
		if _, _, err := s.GetRange(ctx, "vol-r", "blob.enc", 16, 20); !errors.Is(err, ErrRangeNotSatisfiable) {
			t.Fatalf("expected ErrRangeNotSatisfiable, got %v", err)
		}
	})

	t.Run("PutValidationAndNonZeroSeekOrigin", func(t *testing.T) {
		s := newStore(t)
		defer s.Close()

		if _, err := s.EnsureVolume(ctx, "vol-v"); err != nil {
			t.Fatal(err)
		}

		// Invalid names & sizes.
		if err := ValidateAssetName("foo+bar.enc"); !errors.Is(err, ErrInvalidName) {
			t.Fatalf("expected ErrInvalidName for '+', got %v", err)
		}
		if err := ValidateAssetName("../evil.enc"); !errors.Is(err, ErrInvalidName) {
			t.Fatalf("expected ErrInvalidName for '..', got %v", err)
		}
		if err := ValidateVolumeTag("bad.lock"); !errors.Is(err, ErrInvalidName) {
			t.Fatalf("expected ErrInvalidName for '.lock', got %v", err)
		}
		if _, err := s.Put(ctx, "vol-v", "zero.enc", bytes.NewReader(nil), PutOptions{Size: 0}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for Size=0, got %v", err)
		}
		if _, err := s.Put(ctx, "vol-v", "big.enc", bytes.NewReader([]byte("x")), PutOptions{Size: MaxAssetSizeBytes + 1}); !errors.Is(err, ErrAssetTooLarge) {
			t.Fatalf("expected ErrAssetTooLarge, got %v", err)
		}

		// Body starting at non-zero seek offset.
		full := []byte("PREFIX:ACTUAL_PAYLOAD")
		rs := bytes.NewReader(full)
		if _, err := rs.Seek(7, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Put(ctx, "vol-v", "slice.enc", rs, PutOptions{Size: int64(len("ACTUAL_PAYLOAD"))}); err != nil {
			t.Fatalf("Put sliced reader: %v", err)
		}
		rc, _, err := s.Get(ctx, "vol-v", "slice.enc")
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != "ACTUAL_PAYLOAD" {
			t.Fatalf("sliced payload mismatch: %q", got)
		}
	})
}

func TestLocalFSStoreConformance(t *testing.T) {
	RunConformanceSuite(t, func(t *testing.T) BlobStore {
		s, err := NewLocalFSStore(t.TempDir(), LocalFSOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}

func TestLocalFSStoreVolumeFull(t *testing.T) {
	s, err := NewLocalFSStore(t.TempDir(), LocalFSOptions{MaxAssetsPerVolume: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if _, err := s.EnsureVolume(ctx, "vol-cap"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.enc", "b.enc"} {
		if _, err := s.Put(ctx, "vol-cap", name, bytes.NewReader([]byte("ok")), PutOptions{Size: 2}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Put(ctx, "vol-cap", "c.enc", bytes.NewReader([]byte("ok")), PutOptions{Size: 2}); !errors.Is(err, ErrVolumeFull) {
		t.Fatalf("expected ErrVolumeFull, got %v", err)
	}
}
