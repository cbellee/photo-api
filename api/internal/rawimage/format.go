package rawimage

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"path"
	"strings"
)

const MaxFileSize int64 = 128 << 20

// ContentType identifies a supported RAW extension, not the validity of its contents.
func ContentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".cr2":
		return "image/x-canon-cr2"
	case ".rw2":
		return "image/x-panasonic-rw2"
	default:
		return ""
	}
}

func AcceptsMIME(name, contentType string) bool {
	contentType = strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	switch contentType {
	case "", "application/octet-stream", "image/tiff", "image/x-raw":
		return ContentType(name) != ""
	case "image/cr2", "image/x-canon-cr2":
		return ContentType(name) == "image/x-canon-cr2"
	case "image/rw2", "image/x-panasonic-rw2":
		return ContentType(name) == "image/x-panasonic-rw2"
	default:
		return false
	}
}

// ValidateHeader checks the camera container signature and first directory offset.
// Full decoding and camera support are validated asynchronously by LibRaw.
func ValidateHeader(name string, header []byte, size int64) error {
	if len(header) < 24 || size < 26 {
		return fmt.Errorf("truncated RAW header")
	}
	var minOffset uint32
	switch ContentType(name) {
	case "image/x-canon-cr2":
		if !bytes.Equal(header[:4], []byte{'I', 'I', 42, 0}) ||
			!bytes.Equal(header[8:12], []byte{'C', 'R', 2, 0}) {
			return fmt.Errorf("invalid CR2 signature")
		}
		minOffset = 16
	case "image/x-panasonic-rw2":
		if !bytes.Equal(header[:4], []byte{'I', 'I', 85, 0}) ||
			!bytes.Equal(header[8:24], []byte{0x88, 0xe7, 0x74, 0xd8, 0xf8, 0x25, 0x1d, 0x4d, 0x94, 0x7a, 0x6e, 0x77, 0x82, 0x2b, 0x5d, 0x6a}) {
			return fmt.Errorf("invalid RW2 signature")
		}
		minOffset = 24
	default:
		return fmt.Errorf("unsupported RAW extension")
	}
	offset := binary.LittleEndian.Uint32(header[4:8])
	if offset < minOffset || int64(offset)+2 > size {
		return fmt.Errorf("invalid RAW directory offset")
	}
	return nil
}
