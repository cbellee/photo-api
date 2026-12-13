package rawimage

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateHeader(t *testing.T) {
	cr2 := make([]byte, 32)
	copy(cr2, []byte{'I', 'I', 42, 0, 16, 0, 0, 0, 'C', 'R', 2, 0})
	rw2 := []byte{73, 73, 85, 0, 24, 0, 0, 0, 0x88, 0xe7, 0x74, 0xd8, 0xf8, 0x25, 0x1d, 0x4d, 0x94, 0x7a, 0x6e, 0x77, 0x82, 0x2b, 0x5d, 0x6a, 0, 0}
	invalidOffset := append([]byte(nil), cr2...)
	binary.LittleEndian.PutUint32(invalidOffset[4:8], 1000)
	for _, tt := range []struct {
		name string
		data []byte
		ok   bool
	}{
		{"photo.CR2", cr2, true},
		{"photo.cR2", cr2, true},
		{"photo.Rw2", rw2, true},
		{"photo.CR2", rw2, false},
		{"photo.RW2", cr2, false},
		{"photo.CR2", cr2[:12], false},
		{"photo.CR2", invalidOffset, false},
		{"photo.CR2", make([]byte, 32), false},
		{"photo.tiff", cr2, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateHeader(tt.name, tt.data, int64(len(tt.data)))
			if tt.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestAcceptsMIME(t *testing.T) {
	for _, contentType := range []string{"", "application/octet-stream", "image/tiff", "image/x-canon-cr2", "image/cr2", "IMAGE/X-CANON-CR2; charset=binary"} {
		require.True(t, AcceptsMIME("test.CR2", contentType), contentType)
	}
	require.True(t, AcceptsMIME("test.rw2", "image/x-panasonic-rw2"))
	require.False(t, AcceptsMIME("test.CR2", "image/x-panasonic-rw2"))
	require.False(t, AcceptsMIME("test.CR2", "image/jpeg"))
	require.False(t, AcceptsMIME("test.exe", "application/octet-stream"))
}
