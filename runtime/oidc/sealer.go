package oidc

import (
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
)

// sealer encrypts with its first key and decrypts with all of them.
type sealer []cipher.AEAD

func newSealer(keys [][]byte) (sealer, error) {
	if len(keys) == 0 {
		return nil, errors.New("oidc: no key")
	}
	var s sealer
	for i, key := range keys {
		if len(key) != 32 {
			return nil, fmt.Errorf("oidc: key %d has %d bytes, not 32", i+1, len(key))
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCMWithRandomNonce(block)
		if err != nil {
			return nil, err
		}
		s = append(s, aead)
	}
	return s, nil
}

// seal encrypts plain for one use. Only open with the same use can read it.
func (s sealer) seal(plain []byte, use string) []byte {
	return s[0].Seal(nil, nil, plain, []byte(use))
}

func (s sealer) open(sealed []byte, use string) ([]byte, error) {
	for _, aead := range s {
		if plain, err := aead.Open(nil, nil, sealed, []byte(use)); err == nil {
			return plain, nil
		}
	}
	return nil, errors.New("not encrypted with one of the keys")
}
