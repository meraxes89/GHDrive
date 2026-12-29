package crypto

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/meraxes89/GHDrive/internal/config"
)

func testKeyring(t *testing.T) *Keyring {
	t.Helper()
	salt, err := GenerateSalt()
	if err != nil {
		t.Fatal(err)
	}
	var mk [MasterKeySize]byte
	if _, err := rand.Read(mk[:]); err != nil {
		t.Fatal(err)
	}
	kr, err := NewKeyring(1, mk, salt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(kr.Close)
	return kr
}

func encryptBytes(t *testing.T, kr *Keyring, purpose KeyPurpose, ctxID [32]byte, frameSize uint32, plain []byte, knownLen bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	opts := EncryptOptions{
		Purpose:   purpose,
		ContextID: ctxID,
		FrameSize: frameSize,
	}
	if knownLen {
		opts.PlaintextLen = uint64(len(plain))
		if len(plain) == 0 {
			opts.KnowEmpty = true
		}
	}
	w, err := NewEncryptWriter(&buf, kr, opts)
	if err != nil {
		t.Fatalf("NewEncryptWriter: %v", err)
	}
	if len(plain) > 0 {
		if _, err := w.Write(plain); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return buf.Bytes()
}

func decryptBytes(t *testing.T, kr *Keyring, purpose KeyPurpose, ctxID [32]byte, enc []byte) ([]byte, error) {
	t.Helper()
	r, err := NewDecryptReader(bytes.NewReader(enc), kr, purpose, ctxID)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func TestDeriveMasterKeyAndKDF(t *testing.T) {
	params, err := DefaultKDFParams()
	if err != nil {
		t.Fatal(err)
	}
	// Use minimum allowed params in unit tests so test suite stays snappy on Termux.
	params.Time = minKDFTime
	params.MemoryKiB = minKDFMemoryKiB
	params.Threads = 1

	secret := config.NewSecret("correct horse battery staple")
	mk1, err := DeriveMasterKey(secret, params)
	if err != nil {
		t.Fatalf("DeriveMasterKey: %v", err)
	}
	mk2, err := DeriveMasterKey(secret, params)
	if err != nil {
		t.Fatalf("DeriveMasterKey 2: %v", err)
	}
	if mk1 != mk2 {
		t.Fatal("Argon2id derivation is not deterministic")
	}
	if isAllZero(mk1[:]) {
		t.Fatal("derived key must not be all zeros")
	}
}

func TestRoundTripMatrix(t *testing.T) {
	kr := testKeyring(t)
	ek, err := kr.Current()
	if err != nil {
		t.Fatal(err)
	}

	const fs = MinFrameSize // 64 KiB for fast, thorough multi-frame tests
	sizes := []int{0, 1, fs - 1, fs, fs + 1, 3*fs + 17}

	for _, knownLen := range []bool{false, true} {
		for _, sz := range sizes {
			plain := make([]byte, sz)
			if sz > 0 {
				if _, err := rand.Read(plain); err != nil {
					t.Fatal(err)
				}
			}
			ctxID := HashBytes(ek.HashKey, plain)
			enc := encryptBytes(t, kr, PurposeData, ctxID, fs, plain, knownLen)

			// Exact single-final-frame check for empty and exact-multiple blobs.
			if sz == 0 {
				wantLen := HeaderSize + FrameHeaderSize + TagSize
				if len(enc) != wantLen {
					t.Fatalf("empty blob enc len = %d, want %d", len(enc), wantLen)
				}
			}
			if sz == fs {
				wantLen := HeaderSize + FrameHeaderSize + fs + TagSize
				if len(enc) != wantLen {
					t.Fatalf("exact FrameSize blob enc len = %d, want %d (must not emit empty trailing frame)", len(enc), wantLen)
				}
			}

			got, err := decryptBytes(t, kr, PurposeData, ctxID, enc)
			if err != nil {
				t.Fatalf("size=%d knownLen=%v decrypt failed: %v", sz, knownLen, err)
			}
			if !bytes.Equal(got, plain) {
				t.Fatalf("size=%d knownLen=%v round-trip mismatch", sz, knownLen)
			}
		}
	}
}

func TestRandomAccessRangeDecrypt(t *testing.T) {
	kr := testKeyring(t)
	ek, _ := kr.Current()

	const fs = DefaultFrameSize // 4 MiB
	plain := make([]byte, 12*1024*1024)
	if _, err := rand.Read(plain); err != nil {
		t.Fatal(err)
	}
	ctxID := HashBytes(ek.HashKey, plain)
	enc := encryptBytes(t, kr, PurposeData, ctxID, fs, plain, true)

	hdr, err := DecodeHeader(bytes.NewReader(enc))
	if err != nil {
		t.Fatalf("DecodeHeader: %v", err)
	}

	const off = 5 * 1024 * 1024
	const length = 100 * 1024
	fr, err := FrameRangeFor(off, length, fs)
	if err != nil {
		t.Fatalf("FrameRangeFor: %v", err)
	}
	if fr.FirstFrame != 1 || fr.LastFrame != 1 {
		t.Fatalf("unexpected frame range: %+v", fr)
	}

	// Simulate HTTP Range slicing directly on encrypted asset bytes.
	sliceEnd := fr.EndByte + 1
	if sliceEnd > int64(len(enc)) {
		sliceEnd = int64(len(enc))
	}
	encFrame := enc[fr.StartByte:sliceEnd]

	framePlain, isFinal, err := DecryptFrameAt(hdr, kr, PurposeData, ctxID, fr.FirstFrame, encFrame, nil)
	if err != nil {
		t.Fatalf("DecryptFrameAt: %v", err)
	}
	if isFinal {
		t.Fatal("frame 1 of 3 should not be marked final")
	}
	relStart := off - int(fr.FirstFrame)*fs
	want := plain[off : off+length]
	got := framePlain[relStart : relStart+length]
	if !bytes.Equal(got, want) {
		t.Fatal("random-access frame decrypt mismatch")
	}
}

func TestHashReaderAndMetaContextID(t *testing.T) {
	kr := testKeyring(t)
	ek, _ := kr.Current()

	data := []byte("ghdrive content-addressed test payload")
	d1 := HashBytes(ek.HashKey, data)
	d2, n, err := HashReader(ek.HashKey, bytes.NewReader(data))
	if err != nil {
		t.Fatalf("HashReader: %v", err)
	}
	if n != int64(len(data)) || d1 != d2 {
		t.Fatalf("HashReader mismatch: n=%d d1=%x d2=%x", n, d1, d2)
	}

	c1 := MetaContextID(ek.IDKey, "evt", "evt_001.enc")
	c2 := MetaContextID(ek.IDKey, "snap", "evt_001.enc")
	if c1 == c2 {
		t.Fatal("MetaContextID must domain-separate different domains")
	}
}

func TestConcurrentEncryptDecrypt(t *testing.T) {
	kr := testKeyring(t)
	ek, _ := kr.Current()

	const workers = 32
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			plain := bytes.Repeat([]byte{byte(id + 1)}, 128*1024+id*17)
			ctxID := HashBytes(ek.HashKey, plain)

			var buf bytes.Buffer
			w, err := NewEncryptWriter(&buf, kr, EncryptOptions{
				Purpose:      PurposeData,
				ContextID:    ctxID,
				FrameSize:    MinFrameSize,
				PlaintextLen: uint64(len(plain)),
			})
			if err != nil {
				errs <- err
				return
			}
			if _, err := w.Write(plain); err != nil {
				errs <- err
				return
			}
			if err := w.Close(); err != nil {
				errs <- err
				return
			}

			r, err := NewDecryptReader(bytes.NewReader(buf.Bytes()), kr, PurposeData, ctxID)
			if err != nil {
				errs <- err
				return
			}
			defer r.Close()
			got, err := io.ReadAll(r)
			if err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(got, plain) {
				errs <- errors.New("concurrent round-trip mismatch")
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent worker failed: %v", err)
	}
}

func BenchmarkEncryptDecrypt64MiB(b *testing.B) {
	salt, _ := GenerateSalt()
	var mk [MasterKeySize]byte
	_, _ = rand.Read(mk[:])
	kr, _ := NewKeyring(1, mk, salt)
	defer kr.Close()
	ek, _ := kr.Current()

	plain := make([]byte, 64*1024*1024)
	ctxID := HashBytes(ek.HashKey, plain)

	b.SetBytes(int64(len(plain)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var dst bytes.Buffer
		w, err := NewEncryptWriter(&dst, kr, EncryptOptions{
			Purpose:      PurposeData,
			ContextID:    ctxID,
			FrameSize:    DefaultFrameSize,
			PlaintextLen: uint64(len(plain)),
		})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := w.Write(plain); err != nil {
			b.Fatal(err)
		}
		if err := w.Close(); err != nil {
			b.Fatal(err)
		}
		r, err := NewDecryptReader(bytes.NewReader(dst.Bytes()), kr, PurposeData, ctxID)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, r); err != nil {
			b.Fatal(err)
		}
		_ = r.Close()
	}
}
