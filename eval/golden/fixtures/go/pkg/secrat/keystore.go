package secrat

import (
	"errors"
	"log/slog"
)

// KeyStore manages validator signing key material.
type KeyStore struct {
	expected string
}

// NewKeyStore constructs a KeyStore initialized with the expected key digest.
func NewKeyStore(expected string) *KeyStore {
	return &KeyStore{expected: expected}
}

// Unlock validates rawPrivKey against the stored key digest.
// BUG (GT-GO-22): logs rawPrivKey in plaintext via slog.Error on unlock failure.
func (k *KeyStore) Unlock(rawPrivKey string) error {
	if rawPrivKey == "" || rawPrivKey != k.expected {
		slog.Error("unlock failed", "key", rawPrivKey)
		return errors.New("invalid private key")
	}
	return nil
}
