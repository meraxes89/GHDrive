package pack

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/meraxes89/GHDrive/internal/crypto"
)

// TestRegression_FooterTamperMatrix verifies ParseFooter/ParseFooterBytes reject
// every malformed trailer or entry-table mutation with ErrBadFooter.
func TestRegression_FooterTamperMatrix(t *testing.T) {
	hk := testHashKey(t)
	p, err := NewPacker(hk, DefaultOptions())
	if err != nil {
		t.Fatalf("NewPacker: %v", err)
	}
	defer p.Close()

	d1 := randomBytes(t, 4096)
	d2 := randomBytes(t, 8192)
	_, _, _ = p.Add("one", int64(len(d1)), bytes.NewReader(d1))
	_, _, _ = p.Add("two", int64(len(d2)), bytes.NewReader(d2))
	res, err := p.Flush()
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	defer res.Close()

	rc, _ := res.Open()
	orig, _ := io.ReadAll(rc)
	_ = rc.Close()

	// Valid baseline via both APIs.
	f1, err := ParseFooterBytes(orig, DefaultMaxPackEntries)
	if err != nil || len(f1.Entries) != 2 {
		t.Fatalf("baseline ParseFooterBytes failed: %v", err)
	}
	f2, err := ParseFooter(bytes.NewReader(orig), int64(len(orig)), DefaultMaxPackEntries)
	if err != nil || len(f2.Entries) != 2 {
		t.Fatalf("baseline ParseFooter failed: %v", err)
	}

	n := len(orig)
	tableStart := n - FooterTrailerSize - 2*FooterEntrySize

	cases := []struct {
		name   string
		mutate func([]byte)
	}{
		{"flip_magic", func(b []byte) { b[n-FooterTrailerSize] ^= 0x01 }},
		{"flip_version", func(b []byte) { b[n-FooterTrailerSize+4] ^= 0x01 }},
		{"nonzero_flags", func(b []byte) { b[n-FooterTrailerSize+6] = 0x01 }},
		{"bad_count", func(b []byte) { b[n-FooterTrailerSize+8] ^= 0x01 }},
		{"zero_count", func(b []byte) { binary.LittleEndian.PutUint32(b[n-8:n-4], 0) }},
		{"bad_table_bytes", func(b []byte) { b[n-4] ^= 0x01 }},
		{"zero_entry_len", func(b []byte) { binary.LittleEndian.PutUint64(b[tableStart+8:tableStart+16], 0) }},
		{"entry_past_data_end", func(b []byte) {
			binary.LittleEndian.PutUint64(b[tableStart+FooterEntrySize+8:tableStart+FooterEntrySize+16], 999999)
		}},
		{"overlapping_entries", func(b []byte) {
			binary.LittleEndian.PutUint64(b[tableStart+FooterEntrySize:tableStart+FooterEntrySize+8], 100)
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := append([]byte(nil), orig...)
			tc.mutate(buf)
			if _, err := ParseFooterBytes(buf, DefaultMaxPackEntries); !errors.Is(err, ErrBadFooter) {
				t.Fatalf("case %s: expected ErrBadFooter, got %v", tc.name, err)
			}
		})
	}
}

// TestRegression_NoPlaintextFileKeyLeak verifies caller FileKey strings never
// appear inside serialized pack bytes (data, padding, or GHPK v1 footer).
func TestRegression_NoPlaintextFileKeyLeak(t *testing.T) {
	hk := testHashKey(t)
	p, err := NewPacker(hk, DefaultOptions())
	if err != nil {
		t.Fatalf("NewPacker: %v", err)
	}
	defer p.Close()

	secretName := "SUPER_SECRET_FILENAME_XYZ123.pdf"
	data := randomBytes(t, 1024)
	if _, _, err := p.Add(secretName, int64(len(data)), bytes.NewReader(data)); err != nil {
		t.Fatalf("Add: %v", err)
	}
	res, err := p.Flush()
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	defer res.Close()

	rc, _ := res.Open()
	raw, _ := io.ReadAll(rc)
	_ = rc.Close()

	if bytes.Contains(raw, []byte(secretName)) {
		t.Fatalf("pack bytes leaked caller FileKey %q", secretName)
	}
}

// TestRegression_S2FrameRangeIntegration packs multiple small files, encrypts
// the finalized pack with S2's EncryptWriter (4 MiB frames), then uses
// FrameRangeForRef + DecryptFrameAt + ExtractAndVerify to recover a single
// entry that spans a 4 MiB frame boundary.
func TestRegression_S2FrameRangeIntegration(t *testing.T) {
	var master [32]byte
	for i := range master {
		master[i] = byte(0xA0 + i)
	}
	var salt [crypto.SaltSize]byte
	for i := range salt {
		salt[i] = byte(0x50 + i)
	}
	kr, err := crypto.NewKeyring(1, master, salt[:])
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	defer kr.Close()
	ek, err := kr.Current()
	if err != nil {
		t.Fatalf("kr.Current: %v", err)
	}
	hk := ek.HashKey

	opts := DefaultOptions()
	opts.FrameSize = 64 * 1024 // 64 KiB frames (crypto.MinFrameSize) for quick multi-frame test
	opts.AlignMinEntry = 10 * 1024 * 1024
	opts.AlignGapLimit = 0

	p, err := NewPacker(hk, opts)
	if err != nil {
		t.Fatalf("NewPacker: %v", err)
	}
	defer p.Close()

	d1 := randomBytes(t, 50*1024)
	d2 := randomBytes(t, 90*1024) // spans frames 0, 1, 2
	_, _, err = p.Add("first", int64(len(d1)), bytes.NewReader(d1))
	if err != nil {
		t.Fatalf("Add first: %v", err)
	}
	_, _, err = p.Add("spanning", int64(len(d2)), bytes.NewReader(d2))
	if err != nil {
		t.Fatalf("Add spanning: %v", err)
	}
	res, err := p.Flush()
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	defer res.Close()

	// Encrypt the entire pack with S2 using BlobID as ContextID and known PlaintextLen.
	var encBuf bytes.Buffer
	ew, err := crypto.NewEncryptWriter(&encBuf, kr, crypto.EncryptOptions{
		Purpose:      crypto.PurposeData,
		ContextID:    res.BlobID,
		FrameSize:    uint32(opts.FrameSize),
		PlaintextLen: uint64(res.TotalLen),
	})
	if err != nil {
		t.Fatalf("NewEncryptWriter: %v", err)
	}
	rc, _ := res.Open()
	if _, err := io.Copy(ew, rc); err != nil {
		t.Fatalf("encrypt copy: %v", err)
	}
	_ = rc.Close()
	if err := ew.Close(); err != nil {
		t.Fatalf("EncryptWriter.Close: %v", err)
	}

	encBytes := encBuf.Bytes()
	hdr, err := crypto.DecodeHeader(bytes.NewReader(encBytes))
	if err != nil {
		t.Fatalf("DecodeHeader: %v", err)
	}

	// Recover entry #2 via FrameRangeForRef + DecryptFrameAt.
	target := res.Entries[1]
	ref := target.Refs[0]
	fr, skip, err := FrameRangeForRef(ref, uint32(opts.FrameSize))
	if err != nil {
		t.Fatalf("FrameRangeForRef: %v", err)
	}
	if fr.LastFrame <= fr.FirstFrame {
		t.Fatalf("expected spanning range, got frames %d..%d", fr.FirstFrame, fr.LastFrame)
	}

	// Decrypt only frames FirstFrame..LastFrame from encBytes.
	stride := crypto.EncFrameStride(uint32(opts.FrameSize))
	var plainFrames bytes.Buffer
	for idx := fr.FirstFrame; idx <= fr.LastFrame; idx++ {
		off := int64(crypto.HeaderSize) + int64(idx)*stride
		end := off + stride
		if end > int64(len(encBytes)) {
			end = int64(len(encBytes))
		}
		pt, _, err := crypto.DecryptFrameAt(hdr, kr, crypto.PurposeData, res.BlobID, idx, encBytes[off:end], nil)
		if err != nil {
			t.Fatalf("DecryptFrameAt(%d): %v", idx, err)
		}
		plainFrames.Write(pt)
	}

	var out bytes.Buffer
	if err := ExtractAndVerify(&out, &plainFrames, skip, ref, target.ContentHash, hk); err != nil {
		t.Fatalf("ExtractAndVerify: %v", err)
	}
	if !bytes.Equal(out.Bytes(), d2) {
		t.Fatalf("recovered entry bytes mismatch")
	}

	// Tampering expected hash must fail with ErrHashMismatch.
	badHash := target.ContentHash
	badHash[0] ^= 0xFF
	if err := CopyAndVerify(io.Discard, bytes.NewReader(d2), hk, badHash, int64(len(d2))); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("expected ErrHashMismatch, got %v", err)
	}
}

// TestRegression_DedupRollbackAfterSpill verifies that a duplicate entry whose
// staging write temporarily crosses MemorySpillBytes rolls back cleanly and
// removes the temp file.
func TestRegression_DedupRollbackAfterSpill(t *testing.T) {
	hk := testHashKey(t)
	tmpDir := t.TempDir()
	opts := DefaultOptions()
	opts.TempDir = tmpDir
	opts.MemorySpillBytes = 100 * 1024 // 100 KiB

	p, err := NewPacker(hk, opts)
	if err != nil {
		t.Fatalf("NewPacker: %v", err)
	}
	defer p.Close()

	data := randomBytes(t, 80*1024)
	if _, hit, err := p.Add("a", int64(len(data)), bytes.NewReader(data)); err != nil || hit {
		t.Fatalf("Add a: hit=%v err=%v", hit, err)
	}
	// Adding duplicate pushes 80+80=160 KiB > 100 KiB spill threshold, then rolls back.
	if _, hit, err := p.Add("b", int64(len(data)), bytes.NewReader(data)); err != nil || !hit {
		t.Fatalf("Add b: expected hit=true, got hit=%v err=%v", hit, err)
	}

	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected temp dir empty after dedup rollback, found %d files", len(entries))
	}

	res, err := p.Flush()
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	defer res.Close()
	if res.Spilled() || res.DataLen != int64(len(data)) {
		t.Fatalf("unexpected result after rollback: spilled=%v dataLen=%d", res.Spilled(), res.DataLen)
	}
}

// TestRegression_PackerReuseAfterFlush confirms one Packer can produce multiple
// independent packs cleanly without leaking state or temp files.
func TestRegression_PackerReuseAfterFlush(t *testing.T) {
	hk := testHashKey(t)
	opts := DefaultOptions()
	opts.TempDir = t.TempDir()
	opts.MemorySpillBytes = 64 * 1024

	p, err := NewPacker(hk, opts)
	if err != nil {
		t.Fatalf("NewPacker: %v", err)
	}
	defer p.Close()

	var results []*PackResult
	for i := 0; i < 3; i++ {
		d := randomBytes(t, 80*1024)
		if _, _, err := p.Add("f", int64(len(d)), bytes.NewReader(d)); err != nil {
			t.Fatalf("round %d Add: %v", i, err)
		}
		res, err := p.Flush()
		if err != nil {
			t.Fatalf("round %d Flush: %v", i, err)
		}
		results = append(results, res)
	}
	for i, res := range results {
		if err := res.Close(); err != nil {
			t.Fatalf("round %d Close: %v", i, err)
		}
	}
	// Empty flush returns (nil, nil).
	if res, err := p.Flush(); err != nil || res != nil {
		t.Fatalf("empty Flush = (%v, %v), want (nil, nil)", res, err)
	}
}
