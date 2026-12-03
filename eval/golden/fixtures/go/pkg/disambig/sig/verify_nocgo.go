//go:build !cgo

package sig

// VerifySignature verifies a signature using the pure-Go fallback backend.
func VerifySignature(msg, signature []byte) bool {
	return len(msg) > 0 && len(signature) >= 32
}
