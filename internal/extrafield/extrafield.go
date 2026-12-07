// Package extrafield writes and reads the two zip extra fields fastzip uses:
// Extended Timestamp (0x5455) and Info-ZIP New Unix (0x7875). Nothing here
// allocates beyond growing the slice it is given.
package extrafield

import (
	"encoding/binary"
	"errors"
	"io"
	"time"
)

const (
	// ExtendedTimestampID identifies the Extended Timestamp extra field.
	ExtendedTimestampID uint16 = 0x5455

	// UnixNID identifies the Info-ZIP New Unix extra field.
	UnixNID uint16 = 0x7875
)

// ErrInvalidFormat is returned for an extra field that is malformed.
var ErrInvalidFormat = errors.New("invalid extra field format")

// AppendExtendedTimestamp appends an Extended Timestamp field holding only
// the modification time, in Unix seconds, to b.
func AppendExtendedTimestamp(b []byte, modTime time.Time) []byte {
	b = binary.LittleEndian.AppendUint16(b, ExtendedTimestampID)
	b = binary.LittleEndian.AppendUint16(b, 5)
	b = append(b, 1) // flags: modification time present
	return binary.LittleEndian.AppendUint32(b, uint32(modTime.Unix()))
}

// AppendUnixN appends an Info-ZIP New Unix field (version 1) with a 4-byte
// UID and GID to b.
func AppendUnixN(b []byte, uid, gid uint32) []byte {
	b = binary.LittleEndian.AppendUint16(b, UnixNID)
	b = binary.LittleEndian.AppendUint16(b, 11)
	b = append(b, 1, 4)
	b = binary.LittleEndian.AppendUint32(b, uid)
	b = append(b, 4)
	return binary.LittleEndian.AppendUint32(b, gid)
}

// Lookup returns the data of the extra field identified by id. If id appears
// more than once, the last one is returned. It returns io.ErrUnexpectedEOF if
// a field's data is shorter than its header says.
func Lookup(extra []byte, id uint16) (data []byte, ok bool, err error) {
	for len(extra) >= 4 {
		fieldID := binary.LittleEndian.Uint16(extra)
		size := int(binary.LittleEndian.Uint16(extra[2:]))
		extra = extra[4:]
		if len(extra) < size {
			return nil, false, io.ErrUnexpectedEOF
		}
		if fieldID == id {
			data, ok = extra[:size:size], true
		}
		extra = extra[size:]
	}
	return data, ok, nil
}

// ParseUnixN returns the UID and GID held in the data of an Info-ZIP New Unix
// field. An ID wider than 8 bytes keeps only its low 8 bytes.
func ParseUnixN(data []byte) (uid, gid uint64, err error) {
	if len(data) < 1 {
		return 0, 0, ErrInvalidFormat
	}
	data = data[1:] // version

	if uid, data, err = parseID(data); err != nil {
		return 0, 0, err
	}
	if gid, _, err = parseID(data); err != nil {
		return 0, 0, err
	}
	return uid, gid, nil
}

// parseID reads one size-prefixed little-endian ID and returns the rest.
func parseID(data []byte) (id uint64, rest []byte, err error) {
	if len(data) < 1 {
		return 0, nil, ErrInvalidFormat
	}
	size := int(data[0])
	data = data[1:]
	if len(data) < size {
		return 0, nil, ErrInvalidFormat
	}
	for i, c := range data[:min(size, 8)] {
		id |= uint64(c) << (8 * i)
	}
	return id, data[size:], nil
}
