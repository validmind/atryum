// Package secrets encrypts stored credentials with AES-256-GCM.
//
// Encryption is optional. With no key configured the Cipher is nil and every
// value is stored as given, so a first start never has to generate or ask for
// a key. A stored value is recognised by its "enc:v1:" prefix, which lets a
// database hold a mix of plain and encrypted values: plain ones are read as
// they are and become encrypted the next time they are written.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	prefix  = "enc:v1:"
	keySize = 32
)

// ErrKeyMissing is returned when a stored value is encrypted but no key is
// configured.
var ErrKeyMissing = errors.New("stored credential is encrypted but no encryption key is configured (set ATRYUM_ENCRYPTION_KEY)")

// ErrDecrypt is returned when a stored value can't be decrypted, normally
// because the configured key is not the one it was encrypted with.
var ErrDecrypt = errors.New("cannot decrypt stored credential: the encryption key does not match")

// Cipher encrypts and decrypts credential strings. A nil *Cipher is valid and
// stores values unencrypted.
type Cipher struct {
	aead cipher.AEAD
}

// ParseKey decodes a 32-byte key given as base64 or hex, for example the
// output of `openssl rand -base64 32`.
func ParseKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := hex.DecodeString(s); err == nil && len(b) == keySize {
		return b, nil
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == keySize {
			return b, nil
		}
	}
	return nil, fmt.Errorf("encryption key must be 32 bytes, base64 or hex encoded (generate one with: openssl rand -base64 32)")
}

// New returns a Cipher for the key, or nil when key is empty.
func New(key string) (*Cipher, error) {
	if strings.TrimSpace(key) == "" {
		return nil, nil
	}
	raw, err := ParseKey(key)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Cipher{aead: aead}, nil
}

// IsEncrypted reports whether s is an encrypted stored value.
func IsEncrypted(s string) bool { return strings.HasPrefix(s, prefix) }

// Encrypt returns s encrypted, or s unchanged when c is nil, s is empty or s
// is already encrypted.
func (c *Cipher) Encrypt(s string) (string, error) {
	if c == nil || s == "" || IsEncrypted(s) {
		return s, nil
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(s), nil)
	return prefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt returns the plain text of s. A value without the encrypted prefix is
// returned as it is. An encrypted value with no key, or the wrong one, is an
// error rather than a silently garbled credential.
func (c *Cipher) Decrypt(s string) (string, error) {
	if !IsEncrypted(s) {
		return s, nil
	}
	if c == nil {
		return "", ErrKeyMissing
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(s, prefix))
	if err != nil || len(raw) < c.aead.NonceSize() {
		return "", ErrDecrypt
	}
	nonce, body := raw[:c.aead.NonceSize()], raw[c.aead.NonceSize():]
	plain, err := c.aead.Open(nil, nonce, body, nil)
	if err != nil {
		return "", ErrDecrypt
	}
	return string(plain), nil
}
