package vm

import "example.com/cks-golden/pkg/disambig/crypto/bn256/google"

// RunBn256Pairing executes the bn256 pairing precompile using the google backend only.
func RunBn256Pairing(input []byte) bool {
	if len(input) == 0 {
		return false
	}
	return bn256.PairingCheck([][]byte{input})
}
