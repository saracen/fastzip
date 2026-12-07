package extrafield

import (
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The expected bytes are what github.com/saracen/zipextra encoded, which
// fastzip used before this package, so archives are unchanged.
func TestAppendUnixN(t *testing.T) {
	tests := []struct {
		uid, gid uint32
		want     []byte
	}{
		{0, 0, []byte{0x75, 0x78, 0xb, 0x0, 0x1, 0x4, 0x0, 0x0, 0x0, 0x0, 0x4, 0x0, 0x0, 0x0, 0x0}},
		{501, 20, []byte{0x75, 0x78, 0xb, 0x0, 0x1, 0x4, 0xf5, 0x1, 0x0, 0x0, 0x4, 0x14, 0x0, 0x0, 0x0}},
		{1000, 70000, []byte{0x75, 0x78, 0xb, 0x0, 0x1, 0x4, 0xe8, 0x3, 0x0, 0x0, 0x4, 0x70, 0x11, 0x1, 0x0}},
		{1<<32 - 1, 1<<32 - 1, []byte{0x75, 0x78, 0xb, 0x0, 0x1, 0x4, 0xff, 0xff, 0xff, 0xff, 0x4, 0xff, 0xff, 0xff, 0xff}},
	}
	for _, tc := range tests {
		assert.Equal(t, append([]byte("prefix"), tc.want...), AppendUnixN([]byte("prefix"), tc.uid, tc.gid), "uid %d gid %d", tc.uid, tc.gid)
	}
}

func TestAppendExtendedTimestamp(t *testing.T) {
	tests := []struct {
		sec  int64
		want []byte
	}{
		{0, []byte{0x55, 0x54, 0x5, 0x0, 0x1, 0x0, 0x0, 0x0, 0x0}},
		{1700000000, []byte{0x55, 0x54, 0x5, 0x0, 0x1, 0x0, 0xf1, 0x53, 0x65}},
		{1<<32 - 1, []byte{0x55, 0x54, 0x5, 0x0, 0x1, 0xff, 0xff, 0xff, 0xff}},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, AppendExtendedTimestamp(nil, time.Unix(tc.sec, 0)), "sec %d", tc.sec)
	}
}

func TestLookup(t *testing.T) {
	ts := AppendExtendedTimestamp(nil, time.Unix(1700000000, 0))
	unix := AppendUnixN(nil, 1, 2)
	extra := append(append(append([]byte{}, ts...), unix...), 0x55, 0x54, 0, 0)

	tests := []struct {
		name    string
		extra   []byte
		id      uint16
		want    []byte
		wantOK  bool
		wantErr error
	}{
		{"found", extra, UnixNID, unix[4:], true, nil},
		{"last of repeated id", extra, ExtendedTimestampID, []byte{}, true, nil},
		{"missing", extra, 0x000a, nil, false, nil},
		{"empty", nil, UnixNID, nil, false, nil},
		{"trailing bytes too short for a header", append(append([]byte{}, unix...), 1, 2, 3), UnixNID, unix[4:], true, nil},
		{"truncated", unix[:len(unix)-1], UnixNID, nil, false, io.ErrUnexpectedEOF},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, ok, err := Lookup(tc.extra, tc.id)
			require.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, data)
		})
	}
}

func TestParseUnixN(t *testing.T) {
	tests := []struct {
		name     string
		data     []byte
		uid, gid uint64
		wantErr  error
	}{
		{"4-byte ids", AppendUnixN(nil, 1000, 70000)[4:], 1000, 70000, nil},
		{"short ids", []byte{1, 2, 0xe8, 0x03, 1, 0x14}, 1000, 20, nil},
		{"empty ids", []byte{1, 0, 0}, 0, 0, nil},
		{"8-byte id", []byte{1, 8, 1, 2, 3, 4, 5, 6, 7, 8, 1, 9}, 0x0807060504030201, 9, nil},
		{"wide id keeps its low 8 bytes", []byte{1, 9, 1, 0, 0, 0, 0, 0, 0, 0, 0xff, 1, 9}, 1, 9, nil},
		{"empty", nil, 0, 0, ErrInvalidFormat},
		{"no uid size", []byte{1}, 0, 0, ErrInvalidFormat},
		{"uid too short", []byte{1, 4, 0xe8, 3, 0}, 0, 0, ErrInvalidFormat},
		{"no gid size", []byte{1, 4, 0xe8, 3, 0, 0}, 0, 0, ErrInvalidFormat},
		{"gid too short", []byte{1, 4, 0xe8, 3, 0, 0, 4, 1}, 0, 0, ErrInvalidFormat},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			uid, gid, err := ParseUnixN(tc.data)
			require.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, tc.uid, uid)
			assert.Equal(t, tc.gid, gid)
		})
	}
}

func TestNoAllocations(t *testing.T) {
	buf := make([]byte, 0, 64)
	modTime := time.Unix(1700000000, 0)
	allocs := testing.AllocsPerRun(100, func() {
		b := AppendExtendedTimestamp(buf[:0], modTime)
		b = AppendUnixN(b, 1000, 1000)
		data, _, _ := Lookup(b, UnixNID)
		_, _, _ = ParseUnixN(data)
	})
	assert.Zero(t, allocs)
}

func FuzzParseUnixN(f *testing.F) {
	f.Add(AppendUnixN(nil, 1000, 70000))
	f.Add([]byte{0x75, 0x78, 6, 0, 1, 4, 0xe8, 3, 0, 0})
	f.Fuzz(func(t *testing.T, extra []byte) {
		data, ok, err := Lookup(extra, UnixNID)
		if err != nil || !ok {
			return
		}
		_, _, _ = ParseUnixN(data)
	})
}
