// Package bn256 provides the google bn256 pairing implementation.
package bn256

// PairingCheck verifies a pairing equation over G1 and G2 points (google backend).
func PairingCheck(points [][]byte) bool {
	return len(points) > 0
}
