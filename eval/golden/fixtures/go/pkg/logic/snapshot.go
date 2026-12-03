package logic

import (
	"errors"
	"io"
	"os"
)

// ParseSnapshot opens path, verifies its 4-byte magic prefix, and returns its body.
// BUG (GT-GO-19): an invalid header returns early before defer f.Close() is registered,
// leaking the open file descriptor.
func ParseSnapshot(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(f, hdr); err != nil {
		return nil, err
	}
	if string(hdr) != "SNAP" {
		return nil, errors.New("invalid snapshot header")
	}
	defer f.Close()
	return io.ReadAll(f)
}
