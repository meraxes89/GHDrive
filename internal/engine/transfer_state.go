package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	CheckpointMagic   = "GHC1"
	CheckpointVersion = 1
	checkpointHdrSize = 60

	ChunkStatePending  uint8 = 0
	ChunkStateUploaded uint8 = 1
	ChunkStateDeduped  uint8 = 2
)

var errBadCheckpoint = errors.New("engine: invalid chunk checkpoint encoding")

// ChunkRecord stores resume metadata for one chunk of a multi-chunk file.
type ChunkRecord struct {
	Index      uint32
	BlobID     [32]byte
	Offset     int64
	PlainLen   int64
	EncLen     int64
	State      uint8
	ReleaseTag string
	UploadedAt int64 // Unix seconds (0 if unknown); used for AgedChunkTTL Head checks.
}

// ChunkCheckpoint is a versioned GHC1 binary blob stored in
// transfer_queue.done_chunks_blob. Format is parsed identically by S5
// manifest.extractCheckpointBlobIDs for GC protection.
type ChunkCheckpoint struct {
	ContentHash [32]byte
	TotalSize   int64
	ChunkSize   int64
	Chunks      []ChunkRecord
}

// EncodeCheckpoint serializes cp into the GHC1 binary format.
// Header (60B): "GHC1"(4) + ver(1) + flags(1) + reserved(2) + hash(32) + totalSize(8) + chunkSize(8) + count(4)
// Entry: index(4) + blobID(32) + offset(8) + plainLen(8) + encLen(8) + state(1) + tagLen(2) + tag + uploadedAt(8)
func EncodeCheckpoint(cp ChunkCheckpoint) ([]byte, error) {
	total := checkpointHdrSize
	for _, c := range cp.Chunks {
		if len(c.ReleaseTag) > 65535 {
			return nil, fmt.Errorf("%w: release tag too long", errBadCheckpoint)
		}
		total += 63 + len(c.ReleaseTag) + 8
	}
	buf := make([]byte, total)
	copy(buf[0:4], CheckpointMagic)
	buf[4] = CheckpointVersion
	copy(buf[8:40], cp.ContentHash[:])
	binary.LittleEndian.PutUint64(buf[40:48], uint64(cp.TotalSize))
	binary.LittleEndian.PutUint64(buf[48:56], uint64(cp.ChunkSize))
	binary.LittleEndian.PutUint32(buf[56:60], uint32(len(cp.Chunks)))

	off := checkpointHdrSize
	for _, c := range cp.Chunks {
		binary.LittleEndian.PutUint32(buf[off:off+4], c.Index)
		copy(buf[off+4:off+36], c.BlobID[:])
		binary.LittleEndian.PutUint64(buf[off+36:off+44], uint64(c.Offset))
		binary.LittleEndian.PutUint64(buf[off+44:off+52], uint64(c.PlainLen))
		binary.LittleEndian.PutUint64(buf[off+52:off+60], uint64(c.EncLen))
		buf[off+60] = c.State
		binary.LittleEndian.PutUint16(buf[off+61:off+63], uint16(len(c.ReleaseTag)))
		off += 63
		copy(buf[off:off+len(c.ReleaseTag)], c.ReleaseTag)
		off += len(c.ReleaseTag)
		binary.LittleEndian.PutUint64(buf[off:off+8], uint64(c.UploadedAt))
		off += 8
	}
	return buf, nil
}

// DecodeCheckpoint parses a GHC1 binary checkpoint blob.
func DecodeCheckpoint(raw []byte) (ChunkCheckpoint, error) {
	if len(raw) < checkpointHdrSize || string(raw[0:4]) != CheckpointMagic || raw[4] != CheckpointVersion {
		return ChunkCheckpoint{}, errBadCheckpoint
	}
	var cp ChunkCheckpoint
	copy(cp.ContentHash[:], raw[8:40])
	cp.TotalSize = int64(binary.LittleEndian.Uint64(raw[40:48]))
	cp.ChunkSize = int64(binary.LittleEndian.Uint64(raw[48:56]))
	count := int(binary.LittleEndian.Uint32(raw[56:60]))
	if count < 0 || count > 1_000_000 {
		return ChunkCheckpoint{}, errBadCheckpoint
	}
	cp.Chunks = make([]ChunkRecord, 0, count)
	off := checkpointHdrSize
	for i := 0; i < count; i++ {
		if off+63 > len(raw) {
			return ChunkCheckpoint{}, errBadCheckpoint
		}
		var c ChunkRecord
		c.Index = binary.LittleEndian.Uint32(raw[off : off+4])
		copy(c.BlobID[:], raw[off+4:off+36])
		c.Offset = int64(binary.LittleEndian.Uint64(raw[off+36 : off+44]))
		c.PlainLen = int64(binary.LittleEndian.Uint64(raw[off+44 : off+52]))
		c.EncLen = int64(binary.LittleEndian.Uint64(raw[off+52 : off+60]))
		c.State = raw[off+60]
		tagLen := int(binary.LittleEndian.Uint16(raw[off+61 : off+63]))
		off += 63
		if off+tagLen > len(raw) {
			return ChunkCheckpoint{}, errBadCheckpoint
		}
		c.ReleaseTag = string(raw[off : off+tagLen])
		off += tagLen
		// Backward-compatible optional trailing UploadedAt(8).
		if off+8 <= len(raw) {
			c.UploadedAt = int64(binary.LittleEndian.Uint64(raw[off : off+8]))
			off += 8
		}
		cp.Chunks = append(cp.Chunks, c)
	}
	return cp, nil
}
