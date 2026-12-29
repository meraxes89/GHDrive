package pack

import (
	"encoding/binary"
	"fmt"
	"io"
)

const (
	// FooterMagic identifies a GHPK v1 packfile footer.
	FooterMagic = "GHPK"
	// FooterVersion is the locked v1 footer format version.
	FooterVersion uint16 = 1

	FooterEntrySize   = 48 // Offset(8) + Length(8) + ContentHash(32)
	FooterTrailerSize = 16 // Magic(4) + Version(2) + Flags(2) + EntryCount(4) + TableBytes(4)
)

// FooterEntry is a single self-describing record in a GHPK v1 footer table.
// It contains NO filenames, paths, or caller FileKey strings.
type FooterEntry struct {
	Offset      uint64
	Length      uint64
	ContentHash [32]byte
}

// Footer represents the decoded GHPK v1 entry table and trailer.
// No internal CRC is required because S2's AEAD authenticates every frame.
type Footer struct {
	Version    uint16
	Flags      uint16
	Entries    []FooterEntry
	TableBytes uint32
}

// FooterSize returns the exact encoded byte size (table + 16-byte trailer)
// for a pack with n unique entries.
func FooterSize(entryCount int) int64 {
	return int64(entryCount)*int64(FooterEntrySize) + int64(FooterTrailerSize)
}

// EncodeFooter serializes entries followed by the 16-byte GHPK v1 trailer.
func EncodeFooter(entries []FooterEntry) ([]byte, error) {
	if len(entries) == 0 {
		return nil, fmt.Errorf("%w: footer must contain at least 1 entry", ErrBadFooter)
	}
	tableBytes := uint64(len(entries)) * uint64(FooterEntrySize)
	if tableBytes > uint64(^uint32(0)) {
		return nil, fmt.Errorf("%w: footer table exceeds uint32 size", ErrBadFooter)
	}

	buf := make([]byte, tableBytes+FooterTrailerSize)
	for i, e := range entries {
		base := i * FooterEntrySize
		binary.LittleEndian.PutUint64(buf[base:base+8], e.Offset)
		binary.LittleEndian.PutUint64(buf[base+8:base+16], e.Length)
		copy(buf[base+16:base+48], e.ContentHash[:])
	}

	tr := int(tableBytes)
	copy(buf[tr:tr+4], FooterMagic)
	binary.LittleEndian.PutUint16(buf[tr+4:tr+6], FooterVersion)
	binary.LittleEndian.PutUint16(buf[tr+6:tr+8], 0x0000)
	binary.LittleEndian.PutUint32(buf[tr+8:tr+12], uint32(len(entries)))
	binary.LittleEndian.PutUint32(buf[tr+12:tr+16], uint32(tableBytes))
	return buf, nil
}

// ParseFooter decodes and validates a GHPK v1 footer from a complete packfile
// reader (io.ReadSeeker) of totalLen bytes. maxEntries caps allocation for
// untrusted/corrupted inputs (0 uses DefaultMaxPackEntries).
func ParseFooter(rs io.ReadSeeker, totalLen int64, maxEntries int) (Footer, error) {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxPackEntries
	}
	if totalLen < FooterTrailerSize {
		return Footer{}, fmt.Errorf("%w: pack too small (%d bytes)", ErrBadFooter, totalLen)
	}

	if _, err := rs.Seek(totalLen-FooterTrailerSize, io.SeekStart); err != nil {
		return Footer{}, fmt.Errorf("%w: seek trailer: %v", ErrBadFooter, err)
	}
	var trailer [FooterTrailerSize]byte
	if _, err := io.ReadFull(rs, trailer[:]); err != nil {
		return Footer{}, fmt.Errorf("%w: read trailer: %v", ErrBadFooter, err)
	}

	count, tableBytes, ver, flags, err := parseTrailer(trailer, totalLen, maxEntries)
	if err != nil {
		return Footer{}, err
	}

	tableOffset := totalLen - int64(FooterTrailerSize) - int64(tableBytes)
	if _, err := rs.Seek(tableOffset, io.SeekStart); err != nil {
		return Footer{}, fmt.Errorf("%w: seek table: %v", ErrBadFooter, err)
	}
	rawTable := make([]byte, tableBytes)
	if _, err := io.ReadFull(rs, rawTable); err != nil {
		return Footer{}, fmt.Errorf("%w: read table: %v", ErrBadFooter, err)
	}

	entries, err := parseTable(rawTable, count, uint64(tableOffset))
	if err != nil {
		return Footer{}, err
	}
	return Footer{
		Version:    ver,
		Flags:      flags,
		Entries:    entries,
		TableBytes: tableBytes,
	}, nil
}

// ParseFooterBytes decodes and validates a GHPK v1 footer from an in-memory pack.
func ParseFooterBytes(packData []byte, maxEntries int) (Footer, error) {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxPackEntries
	}
	totalLen := int64(len(packData))
	if totalLen < FooterTrailerSize {
		return Footer{}, fmt.Errorf("%w: pack too small (%d bytes)", ErrBadFooter, totalLen)
	}
	var trailer [FooterTrailerSize]byte
	copy(trailer[:], packData[totalLen-FooterTrailerSize:])

	count, tableBytes, ver, flags, err := parseTrailer(trailer, totalLen, maxEntries)
	if err != nil {
		return Footer{}, err
	}
	tableOffset := totalLen - int64(FooterTrailerSize) - int64(tableBytes)
	rawTable := packData[tableOffset : totalLen-int64(FooterTrailerSize)]
	entries, err := parseTable(rawTable, count, uint64(tableOffset))
	if err != nil {
		return Footer{}, err
	}
	return Footer{
		Version:    ver,
		Flags:      flags,
		Entries:    entries,
		TableBytes: tableBytes,
	}, nil
}

func parseTrailer(trailer [FooterTrailerSize]byte, totalLen int64, maxEntries int) (count uint32, tableBytes uint32, ver uint16, flags uint16, err error) {
	if string(trailer[0:4]) != FooterMagic {
		return 0, 0, 0, 0, fmt.Errorf("%w: bad magic %q", ErrBadFooter, string(trailer[0:4]))
	}
	ver = binary.LittleEndian.Uint16(trailer[4:6])
	if ver != FooterVersion {
		return 0, 0, 0, 0, fmt.Errorf("%w: unsupported version %d", ErrBadFooter, ver)
	}
	flags = binary.LittleEndian.Uint16(trailer[6:8])
	if flags != 0 {
		return 0, 0, 0, 0, fmt.Errorf("%w: non-zero flags 0x%04x", ErrBadFooter, flags)
	}
	count = binary.LittleEndian.Uint32(trailer[8:12])
	tableBytes = binary.LittleEndian.Uint32(trailer[12:16])

	if count == 0 {
		return 0, 0, 0, 0, fmt.Errorf("%w: entry count must be > 0", ErrBadFooter)
	}
	if uint64(count) > uint64(maxEntries) {
		return 0, 0, 0, 0, fmt.Errorf("%w: entry count %d exceeds cap %d", ErrBadFooter, count, maxEntries)
	}
	expectedTableBytes := uint64(count) * uint64(FooterEntrySize)
	if uint64(tableBytes) != expectedTableBytes {
		return 0, 0, 0, 0, fmt.Errorf("%w: table bytes %d != expected %d", ErrBadFooter, tableBytes, expectedTableBytes)
	}
	if uint64(totalLen) < uint64(FooterTrailerSize)+expectedTableBytes {
		return 0, 0, 0, 0, fmt.Errorf("%w: footer exceeds pack length %d", ErrBadFooter, totalLen)
	}
	return count, tableBytes, ver, flags, nil
}

func parseTable(rawTable []byte, count uint32, dataEnd uint64) ([]FooterEntry, error) {
	entries := make([]FooterEntry, count)
	var prevEnd uint64
	for i := uint32(0); i < count; i++ {
		base := int(i) * FooterEntrySize
		off := binary.LittleEndian.Uint64(rawTable[base : base+8])
		length := binary.LittleEndian.Uint64(rawTable[base+8 : base+16])
		if length == 0 {
			return nil, fmt.Errorf("%w: entry %d has zero length", ErrBadFooter, i)
		}
		if off > dataEnd || length > dataEnd-off {
			return nil, fmt.Errorf("%w: entry %d [%d, +%d) exceeds data region %d", ErrBadFooter, i, off, length, dataEnd)
		}
		if i > 0 && off < prevEnd {
			return nil, fmt.Errorf("%w: entry %d overlaps or is out of order (off=%d < prevEnd=%d)", ErrBadFooter, i, off, prevEnd)
		}
		prevEnd = off + length

		entries[i] = FooterEntry{
			Offset: off,
			Length: length,
		}
		copy(entries[i].ContentHash[:], rawTable[base+16:base+48])
	}
	return entries, nil
}
