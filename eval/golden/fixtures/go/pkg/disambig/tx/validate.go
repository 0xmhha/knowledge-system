// Package tx validates transaction sender signatures.
package tx

import "example.com/cks-golden/pkg/disambig/sig"

// ValidateSender checks whether the sender signature over msg is valid.
func ValidateSender(msg, signature []byte) bool {
	return sig.VerifySignature(msg, signature)
}
