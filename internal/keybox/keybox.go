// Package keybox encrypts the API keys users save, so a copy of the
// database alone does not give them away.
package keybox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
)

// MinSecretLen is the shortest secret New accepts.
const MinSecretLen = 32

// ErrOpen means the data was sealed with another secret or for another
// owner, or was changed.
var ErrOpen = errors.New("cannot decrypt: the secret has changed or the data is damaged")

// Box seals and opens data with a key derived from a secret.
type Box struct{ aead cipher.AEAD }

// New makes a Box. The secret should be random, e.g. from openssl rand -hex 32.
func New(secret string) (*Box, error) {
	if len(secret) < MinSecretLen {
		return nil, fmt.Errorf("the secret needs at least %d characters; make one with: openssl rand -hex 32", MinSecretLen)
	}
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, "local-scheduler user AI keys v1", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead}, nil
}

// Seal encrypts plain (AES-256-GCM, a new random nonce each time). Open
// needs the same owner: sealed data copied to another owner does not open.
func (b *Box) Seal(plain, owner string) []byte {
	nonce := make([]byte, b.aead.NonceSize())
	rand.Read(nonce) // never fails: the program stops if there is no randomness
	return b.aead.Seal(nonce, nonce, []byte(plain), []byte(owner))
}

// Open decrypts what Seal returned.
func (b *Box) Open(sealed []byte, owner string) (string, error) {
	n := b.aead.NonceSize()
	if len(sealed) < n {
		return "", ErrOpen
	}
	plain, err := b.aead.Open(nil, sealed[:n], sealed[n:], []byte(owner))
	if err != nil {
		return "", ErrOpen
	}
	return string(plain), nil
}
