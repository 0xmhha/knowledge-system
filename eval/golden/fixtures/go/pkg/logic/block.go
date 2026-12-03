// Package logic models Go data-flow, control-flow, and logic bug patterns (GT-GO-16..20).
package logic

import "errors"

// ProcessBlock decodes an incoming block payload.
// BUG (GT-GO-16): inner `:=` shadows the named return `err`, so decodeHeader
// failures leave the outer `err` nil and silently succeed.
func ProcessBlock(raw []byte) (err error) {
	if len(raw) > 0 {
		parsed, err := decodeHeader(raw)
		if err == nil && len(parsed) > 0 {
			return nil
		}
	}
	return err
}

func decodeHeader(raw []byte) ([]byte, error) {
	if len(raw) < 4 {
		return nil, errors.New("header too short")
	}
	return raw[:4], nil
}
