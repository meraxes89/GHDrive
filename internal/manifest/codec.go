package manifest

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"sort"

	"github.com/meraxes89/GHDrive/internal/crypto"
)

const (
	GHM1Magic         = "GHM1"
	GHM1FormatVersion = 0x01
	GHM1HeaderSize    = 8

	RecordKindEvent    uint8 = 0x01
	RecordKindSnapshot uint8 = 0x02

	FlagGzip uint8 = 0x01

	TagEventHeader uint8 = 0x01
	TagSnapHeader  uint8 = 0x02
	TagOpPut       uint8 = 0x10
	TagOpDelete    uint8 = 0x11
	TagOpMove      uint8 = 0x12
	TagBlobRecord  uint8 = 0x13
	TagOpBlobState uint8 = 0x14
	TagSnapEntry   uint8 = 0x20
	TagEndMarker   uint8 = 0xFF

	GzipThresholdBytes = 1024
	MaxEventPlainBytes = 16 * 1024 * 1024
	MaxSnapPlainBytes  = 512 * 1024 * 1024
	MaxOpsPerEvent     = 100_000
	MaxTagPayloadBytes = 16 * 1024 * 1024
)

// EncodeEvent serializes ev into a GHM1 binary envelope (optionally gzipped
// when body >= 1 KiB).
func EncodeEvent(ev *Event) ([]byte, error) {
	if err := ValidateEvent(ev); err != nil {
		return nil, err
	}
	var body bytes.Buffer

	// TagEventHeader
	var hdr bytes.Buffer
	writeLPString(&hdr, ev.DeviceID)
	writeU64(&hdr, ev.Seq)
	packed, err := ev.HLC.Pack()
	if err != nil {
		return nil, err
	}
	writeU64(&hdr, packed)
	writeU32(&hdr, uint32(len(ev.Ops)))
	if err := writeTLV(&body, TagEventHeader, hdr.Bytes()); err != nil {
		return nil, err
	}

	for _, op := range ev.Ops {
		var pb bytes.Buffer
		switch op.Kind {
		case OpPut:
			writeLPString(&pb, op.Path)
			pb.WriteByte(byte(op.EntryKind))
			writeU64(&pb, uint64(op.Size))
			writeU32(&pb, op.Mode)
			writeU64(&pb, uint64(op.ModTimeNS))
			pb.Write(op.ContentHash[:])
			writeLPString(&pb, op.ChunkAlgo)
			writeLPBytes(&pb, EncodeRefs(op.Refs))
			writeInlineBlobs(&pb, op.InlineBlobs)
			if err := writeTLV(&body, TagOpPut, pb.Bytes()); err != nil {
				return nil, err
			}
		case OpDelete:
			writeLPString(&pb, op.Path)
			if err := writeTLV(&body, TagOpDelete, pb.Bytes()); err != nil {
				return nil, err
			}
		case OpMove:
			writeLPString(&pb, op.OldPath)
			writeLPString(&pb, op.Path)
			pb.WriteByte(byte(op.EntryKind))
			writeU64(&pb, uint64(op.Size))
			writeU32(&pb, op.Mode)
			writeU64(&pb, uint64(op.ModTimeNS))
			pb.Write(op.ContentHash[:])
			writeLPString(&pb, op.ChunkAlgo)
			writeLPBytes(&pb, EncodeRefs(op.Refs))
			writeInlineBlobs(&pb, op.InlineBlobs)
			if err := writeTLV(&body, TagOpMove, pb.Bytes()); err != nil {
				return nil, err
			}
		case OpBlobState:
			pb.Write(op.BlobID[:])
			writeLPString(&pb, op.ReleaseTag)
			pb.WriteByte(byte(op.BlobState))
			pb.WriteByte(op.StateReason)
			if err := writeTLV(&body, TagOpBlobState, pb.Bytes()); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("%w: unknown op kind 0x%02x", ErrInvalidOp, op.Kind)
		}
	}

	if err := writeTLV(&body, TagEndMarker, nil); err != nil {
		return nil, err
	}
	return wrapGHM1(RecordKindEvent, body.Bytes())
}

// DecodeEvent parses and validates a GHM1 Event envelope with strict size caps.
func DecodeEvent(raw []byte) (*Event, error) {
	body, err := unwrapGHM1(raw, RecordKindEvent, MaxEventPlainBytes)
	if err != nil {
		return nil, err
	}
	r := bytes.NewReader(body)

	tag, payload, err := readTLV(r)
	if err != nil {
		return nil, err
	}
	if tag != TagEventHeader {
		return nil, fmt.Errorf("%w: expected EventHeader tag, got 0x%02x", ErrCorruptEvent, tag)
	}
	pr := bytes.NewReader(payload)
	devID, err := readLPString(pr, 256)
	if err != nil {
		return nil, err
	}
	seq, err := readU64(pr)
	if err != nil {
		return nil, err
	}
	hlcPacked, err := readU64(pr)
	if err != nil {
		return nil, err
	}
	hlc, err := UnpackHLC(hlcPacked)
	if err != nil {
		return nil, err
	}
	opCount, err := readU32(pr)
	if err != nil {
		return nil, err
	}
	if opCount > MaxOpsPerEvent {
		return nil, fmt.Errorf("%w: op count %d exceeds cap %d", ErrCorruptEvent, opCount, MaxOpsPerEvent)
	}
	if pr.Len() != 0 {
		return nil, fmt.Errorf("%w: trailing bytes in EventHeader", ErrCorruptEvent)
	}

	ev := &Event{
		DeviceID: devID,
		Seq:      seq,
		HLC:      hlc,
		Ops:      make([]EventOp, 0, opCount),
	}

	sawEnd := false
	for {
		tag, payload, err := readTLV(r)
		if err != nil {
			return nil, err
		}
		if tag == TagEndMarker {
			if len(payload) != 0 {
				return nil, fmt.Errorf("%w: non-empty EndMarker", ErrCorruptEvent)
			}
			sawEnd = true
			break
		}
		if uint32(len(ev.Ops)) >= opCount {
			return nil, fmt.Errorf("%w: more ops than declared opCount %d", ErrCorruptEvent, opCount)
		}
		op, err := decodeEventOp(tag, payload)
		if err != nil {
			return nil, err
		}
		ev.Ops = append(ev.Ops, op)
	}
	if !sawEnd || r.Len() != 0 {
		return nil, fmt.Errorf("%w: missing EndMarker or trailing bytes", ErrCorruptEvent)
	}
	if uint32(len(ev.Ops)) != opCount {
		return nil, fmt.Errorf("%w: decoded %d ops != declared %d", ErrCorruptEvent, len(ev.Ops), opCount)
	}
	if err := ValidateEvent(ev); err != nil {
		return nil, err
	}
	return ev, nil
}

func decodeEventOp(tag uint8, payload []byte) (EventOp, error) {
	pr := bytes.NewReader(payload)
	var op EventOp
	switch tag {
	case TagOpPut:
		op.Kind = OpPut
		var err error
		if op.Path, err = readLPString(pr, MaxPathBytes); err != nil {
			return op, err
		}
		ek, err := pr.ReadByte()
		if err != nil {
			return op, fmt.Errorf("%w: truncated EntryKind", ErrCorruptEvent)
		}
		op.EntryKind = EntryKind(ek)
		sz, err := readU64(pr)
		if err != nil {
			return op, err
		}
		op.Size = int64(sz)
		mode, err := readU32(pr)
		if err != nil {
			return op, err
		}
		op.Mode = mode
		mt, err := readU64(pr)
		if err != nil {
			return op, err
		}
		op.ModTimeNS = int64(mt)
		if _, err := io.ReadFull(pr, op.ContentHash[:]); err != nil {
			return op, fmt.Errorf("%w: truncated ContentHash", ErrCorruptEvent)
		}
		if op.ChunkAlgo, err = readLPString(pr, 64); err != nil {
			return op, err
		}
		rawRefs, err := readLPBytes(pr, 1+MaxRefsPerEntry*RefsBlobEntrySz)
		if err != nil {
			return op, err
		}
		if op.Refs, err = DecodeRefs(rawRefs); err != nil {
			return op, err
		}
		if op.InlineBlobs, err = readInlineBlobs(pr); err != nil {
			return op, err
		}
	case TagOpDelete:
		op.Kind = OpDelete
		var err error
		if op.Path, err = readLPString(pr, MaxPathBytes); err != nil {
			return op, err
		}
	case TagOpMove:
		op.Kind = OpMove
		var err error
		if op.OldPath, err = readLPString(pr, MaxPathBytes); err != nil {
			return op, err
		}
		if op.Path, err = readLPString(pr, MaxPathBytes); err != nil {
			return op, err
		}
		ek, err := pr.ReadByte()
		if err != nil {
			return op, fmt.Errorf("%w: truncated EntryKind", ErrCorruptEvent)
		}
		op.EntryKind = EntryKind(ek)
		sz, err := readU64(pr)
		if err != nil {
			return op, err
		}
		op.Size = int64(sz)
		mode, err := readU32(pr)
		if err != nil {
			return op, err
		}
		op.Mode = mode
		mt, err := readU64(pr)
		if err != nil {
			return op, err
		}
		op.ModTimeNS = int64(mt)
		if _, err := io.ReadFull(pr, op.ContentHash[:]); err != nil {
			return op, fmt.Errorf("%w: truncated ContentHash", ErrCorruptEvent)
		}
		if op.ChunkAlgo, err = readLPString(pr, 64); err != nil {
			return op, err
		}
		rawRefs, err := readLPBytes(pr, 1+MaxRefsPerEntry*RefsBlobEntrySz)
		if err != nil {
			return op, err
		}
		if op.Refs, err = DecodeRefs(rawRefs); err != nil {
			return op, err
		}
		if op.InlineBlobs, err = readInlineBlobs(pr); err != nil {
			return op, err
		}
	case TagOpBlobState:
		op.Kind = OpBlobState
		if _, err := io.ReadFull(pr, op.BlobID[:]); err != nil {
			return op, fmt.Errorf("%w: truncated OpBlobState BlobID", ErrCorruptEvent)
		}
		var err error
		if op.ReleaseTag, err = readLPString(pr, 128); err != nil {
			return op, err
		}
		st, err := pr.ReadByte()
		if err != nil {
			return op, fmt.Errorf("%w: truncated OpBlobState state", ErrCorruptEvent)
		}
		op.BlobState = BlobGCState(st)
		rsn, err := pr.ReadByte()
		if err != nil {
			return op, fmt.Errorf("%w: truncated OpBlobState reason", ErrCorruptEvent)
		}
		op.StateReason = rsn
	default:
		return op, fmt.Errorf("%w: unexpected event TLV tag 0x%02x", ErrCorruptEvent, tag)
	}
	if pr.Len() != 0 {
		return op, fmt.Errorf("%w: trailing bytes in op tag 0x%02x", ErrCorruptEvent, tag)
	}
	return op, nil
}

// WriteSnapshot streams a SnapHeader, FileEntry records, and BlobRecords into w
// as a GHM1 Snapshot envelope (gzip-compressed when >= 1 KiB).
func WriteSnapshot(w io.Writer, hdr SnapHeader, iterEntries func(func(FileEntry) error) error, iterBlobs func(func(BlobRecord) error) error) error {
	var body bytes.Buffer
	var hb bytes.Buffer
	writeLPString(&hb, hdr.DeviceID)
	writeU64(&hb, hdr.SnapSeq)
	ch, err := hdr.CreatedHLC.Pack()
	if err != nil {
		return err
	}
	writeU64(&hb, ch)
	pf, err := hdr.PurgeFloorHLC.Pack()
	if err != nil {
		return err
	}
	writeU64(&hb, pf)
	writeSeqSet(&hb, hdr.IncludedSeq)
	writeU64(&hb, hdr.EntryCount)
	writeU64(&hb, hdr.BlobCount)
	if err := writeTLV(&body, TagSnapHeader, hb.Bytes()); err != nil {
		return err
	}

	var entriesWritten uint64
	if iterEntries != nil {
		if err := iterEntries(func(e FileEntry) error {
			var eb bytes.Buffer
			writeLPString(&eb, e.Path)
			eb.WriteByte(byte(e.Kind))
			writeU64(&eb, uint64(e.Size))
			writeU32(&eb, e.Mode)
			writeU64(&eb, uint64(e.ModTimeNS))
			eb.Write(e.ContentHash[:])
			writeLPString(&eb, e.ChunkAlgo)
			writeLPBytes(&eb, EncodeRefs(e.Refs))
			hp, err := e.HLC.Pack()
			if err != nil {
				return err
			}
			writeU64(&eb, hp)
			writeLPString(&eb, e.DeviceID)
			entriesWritten++
			return writeTLV(&body, TagSnapEntry, eb.Bytes())
		}); err != nil {
			return err
		}
	}
	if entriesWritten != hdr.EntryCount {
		return fmt.Errorf("%w: snapshot wrote %d entries != declared %d", ErrCorruptEvent, entriesWritten, hdr.EntryCount)
	}

	var blobsWritten uint64
	if iterBlobs != nil {
		if err := iterBlobs(func(b BlobRecord) error {
			var bb bytes.Buffer
			writeBlobRecord(&bb, b)
			blobsWritten++
			return writeTLV(&body, TagBlobRecord, bb.Bytes())
		}); err != nil {
			return err
		}
	}
	if blobsWritten != hdr.BlobCount {
		return fmt.Errorf("%w: snapshot wrote %d blobs != declared %d", ErrCorruptEvent, blobsWritten, hdr.BlobCount)
	}

	if err := writeTLV(&body, TagEndMarker, nil); err != nil {
		return err
	}

	env, err := wrapGHM1(RecordKindSnapshot, body.Bytes())
	if err != nil {
		return err
	}
	_, err = w.Write(env)
	return err
}

// ReadSnapshotHeader reads only the GHM1 SnapHeader without materializing entries.
func ReadSnapshotHeader(raw []byte) (SnapHeader, error) {
	body, err := unwrapGHM1(raw, RecordKindSnapshot, MaxSnapPlainBytes)
	if err != nil {
		return SnapHeader{}, err
	}
	r := bytes.NewReader(body)
	tag, payload, err := readTLV(r)
	if err != nil {
		return SnapHeader{}, err
	}
	if tag != TagSnapHeader {
		return SnapHeader{}, fmt.Errorf("%w: expected SnapHeader, got 0x%02x", ErrCorruptEvent, tag)
	}
	return decodeSnapHeader(payload)
}

// StreamSnapshot parses a GHM1 Snapshot envelope and streams entries & blobs to
// callbacks without loading all records into memory simultaneously.
func StreamSnapshot(raw []byte, onEntry func(FileEntry) error, onBlob func(BlobRecord) error) (SnapHeader, error) {
	body, err := unwrapGHM1(raw, RecordKindSnapshot, MaxSnapPlainBytes)
	if err != nil {
		return SnapHeader{}, err
	}
	r := bytes.NewReader(body)
	tag, payload, err := readTLV(r)
	if err != nil {
		return SnapHeader{}, err
	}
	if tag != TagSnapHeader {
		return SnapHeader{}, fmt.Errorf("%w: expected SnapHeader, got 0x%02x", ErrCorruptEvent, tag)
	}
	hdr, err := decodeSnapHeader(payload)
	if err != nil {
		return SnapHeader{}, err
	}

	var entryCount, blobCount uint64
	sawEnd := false
	for {
		tag, payload, err := readTLV(r)
		if err != nil {
			return SnapHeader{}, err
		}
		if tag == TagEndMarker {
			if len(payload) != 0 {
				return SnapHeader{}, fmt.Errorf("%w: non-empty EndMarker", ErrCorruptEvent)
			}
			sawEnd = true
			break
		}
		switch tag {
		case TagSnapEntry:
			e, err := decodeSnapEntry(payload)
			if err != nil {
				return SnapHeader{}, err
			}
			entryCount++
			if onEntry != nil {
				if err := onEntry(e); err != nil {
					return SnapHeader{}, err
				}
			}
		case TagBlobRecord:
			b, err := decodeBlobRecord(bytes.NewReader(payload))
			if err != nil {
				return SnapHeader{}, err
			}
			blobCount++
			if onBlob != nil {
				if err := onBlob(b); err != nil {
					return SnapHeader{}, err
				}
			}
		default:
			return SnapHeader{}, fmt.Errorf("%w: unexpected snapshot TLV tag 0x%02x", ErrCorruptEvent, tag)
		}
	}
	if !sawEnd || r.Len() != 0 {
		return SnapHeader{}, fmt.Errorf("%w: missing EndMarker or trailing bytes", ErrCorruptEvent)
	}
	if entryCount != hdr.EntryCount || blobCount != hdr.BlobCount {
		return SnapHeader{}, fmt.Errorf("%w: snapshot count mismatch entries=%d/%d blobs=%d/%d",
			ErrCorruptEvent, entryCount, hdr.EntryCount, blobCount, hdr.BlobCount)
	}
	return hdr, nil
}

func decodeSnapHeader(payload []byte) (SnapHeader, error) {
	pr := bytes.NewReader(payload)
	var hdr SnapHeader
	var err error
	if hdr.DeviceID, err = readLPString(pr, 256); err != nil {
		return hdr, err
	}
	if hdr.SnapSeq, err = readU64(pr); err != nil {
		return hdr, err
	}
	ch, err := readU64(pr)
	if err != nil {
		return hdr, err
	}
	if hdr.CreatedHLC, err = UnpackHLC(ch); err != nil {
		return hdr, err
	}
	pf, err := readU64(pr)
	if err != nil {
		return hdr, err
	}
	if hdr.PurgeFloorHLC, err = UnpackHLC(pf); err != nil {
		return hdr, err
	}
	if hdr.IncludedSeq, err = readSeqSet(pr); err != nil {
		return hdr, err
	}
	if hdr.EntryCount, err = readU64(pr); err != nil {
		return hdr, err
	}
	if hdr.BlobCount, err = readU64(pr); err != nil {
		return hdr, err
	}
	if pr.Len() != 0 {
		return hdr, fmt.Errorf("%w: trailing bytes in SnapHeader", ErrCorruptEvent)
	}
	return hdr, nil
}

func decodeSnapEntry(payload []byte) (FileEntry, error) {
	pr := bytes.NewReader(payload)
	var e FileEntry
	var err error
	if e.Path, err = readLPString(pr, MaxPathBytes); err != nil {
		return e, err
	}
	if err := ValidateLogicalPath(e.Path); err != nil {
		return e, err
	}
	kb, err := pr.ReadByte()
	if err != nil {
		return e, fmt.Errorf("%w: truncated snap entry kind", ErrCorruptEvent)
	}
	e.Kind = EntryKind(kb)
	sz, err := readU64(pr)
	if err != nil {
		return e, err
	}
	e.Size = int64(sz)
	if e.Mode, err = readU32(pr); err != nil {
		return e, err
	}
	mt, err := readU64(pr)
	if err != nil {
		return e, err
	}
	e.ModTimeNS = int64(mt)
	if _, err := io.ReadFull(pr, e.ContentHash[:]); err != nil {
		return e, fmt.Errorf("%w: truncated snap ContentHash", ErrCorruptEvent)
	}
	if e.ChunkAlgo, err = readLPString(pr, 64); err != nil {
		return e, err
	}
	rawRefs, err := readLPBytes(pr, 1+MaxRefsPerEntry*RefsBlobEntrySz)
	if err != nil {
		return e, err
	}
	if e.Refs, err = DecodeRefs(rawRefs); err != nil {
		return e, err
	}
	hp, err := readU64(pr)
	if err != nil {
		return e, err
	}
	if e.HLC, err = UnpackHLC(hp); err != nil {
		return e, err
	}
	if e.DeviceID, err = readLPString(pr, 256); err != nil {
		return e, err
	}
	if pr.Len() != 0 {
		return e, fmt.Errorf("%w: trailing bytes in SnapEntry", ErrCorruptEvent)
	}
	return e, nil
}

// EncryptMetaBlob encrypts plaintext under S2 PurposeMeta binding assetName via
// MetaContextID(idKey, domain, assetName).
func EncryptMetaBlob(kr *crypto.Keyring, domain, assetName string, plaintext []byte) ([]byte, error) {
	ek, err := kr.Current()
	if err != nil {
		return nil, err
	}
	ctxID := crypto.MetaContextID(ek.IDKey, domain, assetName)
	var out bytes.Buffer
	ew, err := crypto.NewEncryptWriter(&out, kr, crypto.EncryptOptions{
		Purpose:      crypto.PurposeMeta,
		ContextID:    ctxID,
		PlaintextLen: uint64(len(plaintext)),
		KnowEmpty:    len(plaintext) == 0,
	})
	if err != nil {
		return nil, err
	}
	if _, err := ew.Write(plaintext); err != nil {
		return nil, err
	}
	if err := ew.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// DecryptMetaBlob decrypts and authenticates a control-plane blob using S2
// PurposeMeta and enforces maxPlainBytes to bound memory.
func DecryptMetaBlob(kr *crypto.Keyring, domain, assetName string, ciphertext []byte, maxPlainBytes int64) ([]byte, error) {
	ek, err := kr.Current()
	if err != nil {
		return nil, err
	}
	ctxID := crypto.MetaContextID(ek.IDKey, domain, assetName)
	dr, err := crypto.NewDecryptReader(bytes.NewReader(ciphertext), kr, crypto.PurposeMeta, ctxID)
	if err != nil {
		return nil, err
	}
	defer dr.Close()
	limited := io.LimitReader(dr, maxPlainBytes+1)
	plain, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(plain)) > maxPlainBytes {
		return nil, fmt.Errorf("%w: decrypted meta blob exceeds limit %d", ErrCorruptEvent, maxPlainBytes)
	}
	return plain, nil
}

func wrapGHM1(kind uint8, body []byte) ([]byte, error) {
	var out bytes.Buffer
	out.WriteString(GHM1Magic)
	out.WriteByte(GHM1FormatVersion)
	out.WriteByte(kind)

	if len(body) >= GzipThresholdBytes {
		out.WriteByte(FlagGzip)
		out.WriteByte(0x00)
		gz := gzip.NewWriter(&out)
		if _, err := gz.Write(body); err != nil {
			_ = gz.Close()
			return nil, err
		}
		if err := gz.Close(); err != nil {
			return nil, err
		}
		return out.Bytes(), nil
	}

	out.WriteByte(0x00)
	out.WriteByte(0x00)
	out.Write(body)
	return out.Bytes(), nil
}

func unwrapGHM1(raw []byte, expectedKind uint8, maxPlain int64) ([]byte, error) {
	if len(raw) < GHM1HeaderSize {
		return nil, fmt.Errorf("%w: GHM1 header too short (%d bytes)", ErrCorruptEvent, len(raw))
	}
	if string(raw[0:4]) != GHM1Magic {
		return nil, fmt.Errorf("%w: bad GHM1 magic %q", ErrCorruptEvent, string(raw[0:4]))
	}
	if raw[4] != GHM1FormatVersion {
		return nil, fmt.Errorf("%w: unsupported GHM1 version %d", ErrSchemaVersion, raw[4])
	}
	if raw[5] != expectedKind {
		return nil, fmt.Errorf("%w: unexpected GHM1 record kind 0x%02x (want 0x%02x)", ErrCorruptEvent, raw[5], expectedKind)
	}
	flags := raw[6]
	if raw[7] != 0x00 || (flags & ^FlagGzip) != 0 {
		return nil, fmt.Errorf("%w: invalid GHM1 flags 0x%02x / reserved 0x%02x", ErrCorruptEvent, flags, raw[7])
	}

	payload := raw[GHM1HeaderSize:]
	if flags&FlagGzip != 0 {
		gz, err := gzip.NewReader(bytes.NewReader(payload))
		if err != nil {
			return nil, fmt.Errorf("%w: invalid gzip stream: %v", ErrCorruptEvent, err)
		}
		defer gz.Close()
		decompressed, err := io.ReadAll(io.LimitReader(gz, maxPlain+1))
		if err != nil {
			return nil, fmt.Errorf("%w: gzip read failed: %v", ErrCorruptEvent, err)
		}
		if int64(len(decompressed)) > maxPlain {
			return nil, fmt.Errorf("%w: decompressed payload exceeds limit %d", ErrCorruptEvent, maxPlain)
		}
		return decompressed, nil
	}

	if int64(len(payload)) > maxPlain {
		return nil, fmt.Errorf("%w: uncompressed payload exceeds limit %d", ErrCorruptEvent, maxPlain)
	}
	return payload, nil
}

// --- TLV & primitive helpers ---

func writeTLV(w *bytes.Buffer, tag uint8, payload []byte) error {
	if len(payload) > MaxTagPayloadBytes {
		return fmt.Errorf("%w: TLV payload too large (%d)", ErrCorruptEvent, len(payload))
	}
	w.WriteByte(tag)
	writeU32(w, uint32(len(payload)))
	w.Write(payload)
	return nil
}

func readTLV(r *bytes.Reader) (uint8, []byte, error) {
	tag, err := r.ReadByte()
	if err != nil {
		return 0, nil, fmt.Errorf("%w: truncated TLV tag", ErrCorruptEvent)
	}
	n, err := readU32(r)
	if err != nil {
		return 0, nil, err
	}
	if n > MaxTagPayloadBytes {
		return 0, nil, fmt.Errorf("%w: TLV payload length %d exceeds cap %d", ErrCorruptEvent, n, MaxTagPayloadBytes)
	}
	if int64(n) > int64(r.Len()) {
		return 0, nil, fmt.Errorf("%w: truncated TLV payload (need %d, have %d)", ErrCorruptEvent, n, r.Len())
	}
	buf := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, buf); err != nil {
			return 0, nil, fmt.Errorf("%w: read TLV payload: %v", ErrCorruptEvent, err)
		}
	}
	return tag, buf, nil
}

func writeU32(w *bytes.Buffer, v uint32) {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	w.Write(b[:])
}

func writeU64(w *bytes.Buffer, v uint64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	w.Write(b[:])
}

func readU32(r *bytes.Reader) (uint32, error) {
	var b [4]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, fmt.Errorf("%w: truncated uint32", ErrCorruptEvent)
	}
	return binary.LittleEndian.Uint32(b[:]), nil
}

func readU64(r *bytes.Reader) (uint64, error) {
	var b [8]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, fmt.Errorf("%w: truncated uint64", ErrCorruptEvent)
	}
	return binary.LittleEndian.Uint64(b[:]), nil
}

func writeLPString(w *bytes.Buffer, s string) {
	writeU32(w, uint32(len(s)))
	w.WriteString(s)
}

func readLPString(r *bytes.Reader, maxLen int) (string, error) {
	b, err := readLPBytes(r, maxLen)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func writeLPBytes(w *bytes.Buffer, b []byte) {
	writeU32(w, uint32(len(b)))
	w.Write(b)
}

func readLPBytes(r *bytes.Reader, maxLen int) ([]byte, error) {
	n, err := readU32(r)
	if err != nil {
		return nil, err
	}
	if int(n) > maxLen || int64(n) > int64(r.Len()) {
		return nil, fmt.Errorf("%w: length-prefixed field %d exceeds cap %d or remaining %d", ErrCorruptEvent, n, maxLen, r.Len())
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]byte, n)
	if _, err := io.ReadFull(r, out); err != nil {
		return nil, fmt.Errorf("%w: truncated LP field", ErrCorruptEvent)
	}
	return out, nil
}

func writeInlineBlobs(w *bytes.Buffer, blobs []BlobRecord) {
	writeU32(w, uint32(len(blobs)))
	for _, b := range blobs {
		writeBlobRecord(w, b)
	}
}

func readInlineBlobs(r *bytes.Reader) ([]BlobRecord, error) {
	n, err := readU32(r)
	if err != nil {
		return nil, err
	}
	if n > MaxRefsPerEntry {
		return nil, fmt.Errorf("%w: inline blob count %d exceeds cap", ErrCorruptEvent, n)
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]BlobRecord, n)
	for i := uint32(0); i < n; i++ {
		b, err := decodeBlobRecord(r)
		if err != nil {
			return nil, err
		}
		out[i] = b
	}
	return out, nil
}

func writeBlobRecord(w *bytes.Buffer, b BlobRecord) {
	w.Write(b.BlobID[:])
	writeLPString(w, b.ReleaseTag)
	writeU64(w, uint64(b.EncSize))
	writeU64(w, uint64(b.PlainSize))
	w.WriteByte(byte(b.Kind))
	hp, _ := b.CreatedHLC.Pack()
	writeU64(w, hp)
	writeLPString(w, b.DeviceID)
}

func decodeBlobRecord(r *bytes.Reader) (BlobRecord, error) {
	var b BlobRecord
	if _, err := io.ReadFull(r, b.BlobID[:]); err != nil {
		return b, fmt.Errorf("%w: truncated BlobID", ErrCorruptEvent)
	}
	var err error
	if b.ReleaseTag, err = readLPString(r, 128); err != nil {
		return b, err
	}
	es, err := readU64(r)
	if err != nil {
		return b, err
	}
	ps, err := readU64(r)
	if err != nil {
		return b, err
	}
	b.EncSize = int64(es)
	b.PlainSize = int64(ps)
	kb, err := r.ReadByte()
	if err != nil {
		return b, fmt.Errorf("%w: truncated blob kind", ErrCorruptEvent)
	}
	b.Kind = BlobKind(kb)
	hp, err := readU64(r)
	if err != nil {
		return b, err
	}
	if b.CreatedHLC, err = UnpackHLC(hp); err != nil {
		return b, err
	}
	if b.DeviceID, err = readLPString(r, 256); err != nil {
		return b, err
	}
	return b, nil
}

func writeSeqSet(w *bytes.Buffer, ss SeqSet) {
	keys := make([]string, 0, len(ss))
	for k := range ss {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	writeU32(w, uint32(len(keys)))
	for _, dev := range keys {
		writeLPString(w, dev)
		ranges := ss[dev]
		writeU32(w, uint32(len(ranges)))
		for _, rg := range ranges {
			writeU64(w, rg.Lo)
			writeU64(w, rg.Hi)
		}
	}
}

func readSeqSet(r *bytes.Reader) (SeqSet, error) {
	devCount, err := readU32(r)
	if err != nil {
		return nil, err
	}
	ss := make(SeqSet, devCount)
	for i := uint32(0); i < devCount; i++ {
		dev, err := readLPString(r, 256)
		if err != nil {
			return nil, err
		}
		rc, err := readU32(r)
		if err != nil {
			return nil, err
		}
		ranges := make([]SeqRange, rc)
		for j := uint32(0); j < rc; j++ {
			lo, err := readU64(r)
			if err != nil {
				return nil, err
			}
			hi, err := readU64(r)
			if err != nil {
				return nil, err
			}
			ranges[j] = SeqRange{Lo: lo, Hi: hi}
		}
		ss[dev] = normalizeRanges(ranges)
	}
	return ss, nil
}
