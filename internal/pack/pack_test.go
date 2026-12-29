package pack

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/meraxes89/GHDrive/internal/crypto"
)

func testHashKey(t *testing.T) [32]byte {
	t.Helper()
	var k [32]byte
	for i := range k {
		k[i] = byte(i + 1)
	}
	return k
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return b
}

func TestClassifySizeBoundaries(t *testing.T) {
	opts := DefaultOptions()
	const mib = 1024 * 1024

	cases := []struct {
		name string
		size int64
		want PlacementMode
	}{
		{"zero", 0, PlacementEmpty},
		{"one_byte", 1, PlacementPack},
		{"below_standalone", 16*mib - 1, PlacementPack},
		{"at_standalone", 16 * mib, PlacementStandalone},
		{"below_chunk", 64*mib - 1, PlacementStandalone},
		{"at_chunk", 64 * mib, PlacementChunked},
		{"above_chunk", 64*mib + 1, PlacementChunked},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ClassifySize(tc.size, opts)
			if err != nil {
				t.Fatalf("ClassifySize(%d): %v", tc.size, err)
			}
			if got != tc.want {
				t.Fatalf("ClassifySize(%d) = %s, want %s", tc.size, got, tc.want)
			}
		})
	}

	if _, err := ClassifySize(-1, opts); !errors.Is(err, ErrInvalidSize) {
		t.Fatalf("expected ErrInvalidSize for negative size, got %v", err)
	}
}

func TestEmptyEntry(t *testing.T) {
	hk := testHashKey(t)
	e := EmptyEntry("empty.txt", hk)
	if e.Size != 0 || len(e.Refs) != 0 {
		t.Fatalf("expected zero size and nil refs, got %+v", e)
	}
	want := crypto.HashBytes(hk, nil)
	if e.ContentHash != want {
		t.Fatalf("empty ContentHash mismatch")
	}
}

func TestChunkerSeekableAndStreamParity(t *testing.T) {
	hk := testHashKey(t)
	opts := Options{
		ChunkSize:           256 * 1024, // 256 KiB for fast tests
		StandaloneThreshold: 64 * 1024,
		TempDir:             t.TempDir(),
	}
	ch, err := NewChunker(hk, opts)
	if err != nil {
		t.Fatalf("NewChunker: %v", err)
	}

	for _, total := range []int{64 * 1024, 256 * 1024, 256*1024 + 1, 600 * 1024} {
		data := randomBytes(t, total)

		rs := bytes.NewReader(data)
		seekRes, err := ch.PlanSeekable(rs, int64(len(data)))
		if err != nil {
			t.Fatalf("PlanSeekable(%d): %v", total, err)
		}
		if pos, _ := rs.Seek(0, io.SeekCurrent); pos != 0 {
			t.Fatalf("PlanSeekable did not restore seek offset: %d", pos)
		}

		var gotChunks []ChunkInfo
		var reassembled bytes.Buffer
		streamRes, err := ch.SplitStream(bytes.NewReader(data), int64(len(data)), func(sc *StagedChunk) error {
			rc, err := sc.Open()
			if err != nil {
				return err
			}
			defer rc.Close()
			if _, err := io.Copy(&reassembled, rc); err != nil {
				return err
			}
			gotChunks = append(gotChunks, sc.Info)
			return nil
		})
		if err != nil {
			t.Fatalf("SplitStream(%d): %v", total, err)
		}
		if !bytes.Equal(reassembled.Bytes(), data) {
			t.Fatalf("reassembled stream mismatch for size %d", total)
		}
		if seekRes.ContentHash != streamRes.ContentHash {
			t.Fatalf("ContentHash mismatch between seekable and stream for size %d", total)
		}
		if len(seekRes.Chunks) != len(streamRes.Chunks) || len(gotChunks) != len(seekRes.Chunks) {
			t.Fatalf("chunk count mismatch for size %d", total)
		}
		for i := range seekRes.Chunks {
			if seekRes.Chunks[i] != streamRes.Chunks[i] {
				t.Fatalf("chunk %d mismatch: %+v vs %+v", i, seekRes.Chunks[i], streamRes.Chunks[i])
			}
		}
	}
}

func TestPackerHybridAlignment(t *testing.T) {
	hk := testHashKey(t)
	const (
		frameSize = 4 * 1024 * 1024
		mib       = 1024 * 1024
	)
	opts := DefaultOptions()
	opts.TempDir = t.TempDir()

	p, err := NewPacker(hk, opts)
	if err != nil {
		t.Fatalf("NewPacker: %v", err)
	}
	defer p.Close()

	// Entry 1: 3.7 MiB -> leaves 300 KiB (< 512 KiB) in first 4 MiB frame.
	d1 := randomBytes(t, 3*mib+724*1024)
	if _, _, err := p.Add("a.bin", int64(len(d1)), bytes.NewReader(d1)); err != nil {
		t.Fatalf("Add a: %v", err)
	}

	// Entry 2: 200 KiB (< 1 MiB AlignMinEntry) -> MUST pack tightly (0 pad).
	d2 := randomBytes(t, 200*1024)
	m2, _, err := p.Add("small.bin", int64(len(d2)), bytes.NewReader(d2))
	if err != nil {
		t.Fatalf("Add small: %v", err)
	}
	if m2.Refs[0].Offset != int64(len(d1)) {
		t.Fatalf("small entry should pack tightly at %d, got %d", len(d1), m2.Refs[0].Offset)
	}

	// Now dataLen = 3.9 MiB + ~24 KiB -> remaining in frame = 100 KiB (<= 512 KiB).
	// Entry 3: 1 MiB (>= AlignMinEntry) -> MUST align cleanly to 4 MiB boundary.
	d3 := randomBytes(t, mib)
	m3, _, err := p.Add("medium.bin", int64(len(d3)), bytes.NewReader(d3))
	if err != nil {
		t.Fatalf("Add medium: %v", err)
	}
	if m3.Refs[0].Offset != frameSize {
		t.Fatalf("medium entry should align to %d, got %d", frameSize, m3.Refs[0].Offset)
	}

	// Entry 4: 1 MiB immediately after entry 3 (offset = 5 MiB, rem = 3 MiB > 512 KiB) -> NO pad.
	d4 := randomBytes(t, mib)
	m4, _, err := p.Add("medium2.bin", int64(len(d4)), bytes.NewReader(d4))
	if err != nil {
		t.Fatalf("Add medium2: %v", err)
	}
	if m4.Refs[0].Offset != frameSize+mib {
		t.Fatalf("medium2 should not pad, want %d got %d", frameSize+mib, m4.Refs[0].Offset)
	}

	res, err := p.Flush()
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	defer res.Close()

	wantPad := int64(frameSize) - int64(len(d1)+len(d2))
	if res.PaddingBytes != wantPad {
		t.Fatalf("PaddingBytes = %d, want %d", res.PaddingBytes, wantPad)
	}
}

func TestPackerIntraPackDedup(t *testing.T) {
	hk := testHashKey(t)
	opts := DefaultOptions()
	opts.TempDir = t.TempDir()

	p, err := NewPacker(hk, opts)
	if err != nil {
		t.Fatalf("NewPacker: %v", err)
	}
	defer p.Close()

	dup := randomBytes(t, 128*1024)
	m1, hit1, err := p.Add("f1", int64(len(dup)), bytes.NewReader(dup))
	if err != nil || hit1 {
		t.Fatalf("Add f1: hit=%v err=%v", hit1, err)
	}
	m2, hit2, err := p.Add("f2", int64(len(dup)), bytes.NewReader(dup))
	if err != nil || !hit2 {
		t.Fatalf("Add f2: expected dedup hit, got hit=%v err=%v", hit2, err)
	}
	m3, hit3, err := p.Add("f3", int64(len(dup)), bytes.NewReader(dup))
	if err != nil || !hit3 {
		t.Fatalf("Add f3: expected dedup hit, got hit=%v err=%v", hit3, err)
	}

	res, err := p.Flush()
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	defer res.Close()

	if res.UniqueCount != 1 || res.DedupHits != 2 || len(res.Entries) != 3 {
		t.Fatalf("unexpected dedup stats: unique=%d hits=%d entries=%d", res.UniqueCount, res.DedupHits, len(res.Entries))
	}
	if res.DataLen != int64(len(dup)) {
		t.Fatalf("DataLen=%d, want %d (duplicate bytes must not remain)", res.DataLen, len(dup))
	}
	if m1.ContentHash != m2.ContentHash || m2.ContentHash != m3.ContentHash {
		t.Fatalf("content hashes differ across duplicates")
	}
	ref0 := res.Entries[0].Refs[0]
	for i := 1; i < 3; i++ {
		if res.Entries[i].Refs[0] != ref0 {
			t.Fatalf("entry %d ref %+v != %+v", i, res.Entries[i].Refs[0], ref0)
		}
	}

	rc, err := res.Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	raw, _ := io.ReadAll(rc)
	_ = rc.Close()

	if got := crypto.HashBytes(hk, raw); got != res.BlobID {
		t.Fatalf("BlobID does not match keyed BLAKE3 of finalized pack")
	}
	footer, err := ParseFooterBytes(raw, opts.MaxPackEntries)
	if err != nil {
		t.Fatalf("ParseFooterBytes: %v", err)
	}
	if len(footer.Entries) != 1 {
		t.Fatalf("footer EntryCount = %d, want 1", len(footer.Entries))
	}
}

func TestPackerSpilloverAndCleanup(t *testing.T) {
	hk := testHashKey(t)
	tmpDir := t.TempDir()
	opts := DefaultOptions()
	opts.TempDir = tmpDir
	opts.MemorySpillBytes = 4 * 1024 * 1024

	p, err := NewPacker(hk, opts)
	if err != nil {
		t.Fatalf("NewPacker: %v", err)
	}
	defer p.Close()

	// Add 10 MiB across 10 x 1 MiB files.
	var expected bytes.Buffer
	for i := 0; i < 10; i++ {
		chunk := randomBytes(t, 1024*1024)
		expected.Write(chunk)
		if _, _, err := p.Add("f", int64(len(chunk)), bytes.NewReader(chunk)); err != nil {
			t.Fatalf("Add %d: %v", i, err)
		}
	}

	res, err := p.Flush()
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if !res.Spilled() {
		t.Fatalf("expected pack to spill to disk")
	}
	tmpPath := res.TempPath()
	info, err := os.Stat(tmpPath)
	if err != nil {
		t.Fatalf("Stat spilled temp file: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Fatalf("expected 0600 perms on temp file, got %o", mode)
	}

	// Read back and verify data prefix matches.
	rc, err := res.Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	raw, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(raw[:expected.Len()], expected.Bytes()) {
		t.Fatalf("spilled pack data mismatch")
	}
	if got := crypto.HashBytes(hk, raw); got != res.BlobID {
		t.Fatalf("spilled pack BlobID mismatch")
	}

	// Close deletes temp file idempotently.
	if err := res.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp file %s to be deleted after Close, err=%v", tmpPath, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("second Close should be idempotent, got %v", err)
	}
}
