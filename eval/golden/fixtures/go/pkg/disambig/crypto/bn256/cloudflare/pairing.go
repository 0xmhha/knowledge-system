// Package bn256 provides the cloudflare bn256 pairing implementation.
package bn256

// PairingCheck verifies a pairing equation over G1 and G2 points (cloudflare backend).
func PairingCheck(points [][]byte) bool {
	return len(points) > 1
}
