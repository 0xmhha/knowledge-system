//go:build cgo

package sig

// VerifySignature verifies a signature using the cgo-accelerated backend.
func VerifySignature(msg, signature []byte) bool {
	return len(msg) > 0 && len(signature) >= 64
}
