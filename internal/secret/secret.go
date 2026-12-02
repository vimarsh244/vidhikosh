// Package secret encrypts values at rest and makes tokens. All keys derive
// from SECRET_KEY, one per purpose.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
)

// Box encrypts and authenticates for one purpose.
type Box struct {
	aead cipher.AEAD
	mac  []byte
}

// New derives a Box from the master key.
func New(master, purpose string) *Box {
	k, err := hkdf.Key(sha256.New, []byte(master), nil, "vidhikosh/"+purpose, 64)
	if err != nil {
		panic(err)
	}
	b, err := aes.NewCipher(k[:32])
	if err != nil {
		panic(err)
	}
	g, err := cipher.NewGCM(b)
	if err != nil {
		panic(err)
	}
	return &Box{aead: g, mac: k[32:]}
}

// ErrDecrypt means the value was made with another key or was altered.
var ErrDecrypt = errors.New("cannot decrypt: SECRET_KEY may have changed")

// SealBytes encrypts b, binding it to context.
func (x *Box) SealBytes(b []byte, context string) []byte {
	n := make([]byte, x.aead.NonceSize())
	rand.Read(n)
	return x.aead.Seal(n, n, b, []byte(context))
}

// OpenBytes reverses SealBytes.
func (x *Box) OpenBytes(b []byte, context string) ([]byte, error) {
	ns := x.aead.NonceSize()
	if len(b) < ns {
		return nil, ErrDecrypt
	}
	out, err := x.aead.Open(nil, b[:ns], b[ns:], []byte(context))
	if err != nil {
		return nil, ErrDecrypt
	}
	return out, nil
}

// Seal encrypts a string.
func (x *Box) Seal(s, context string) string {
	return "v1:" + base64.RawURLEncoding.EncodeToString(x.SealBytes([]byte(s), context))
}

// Open reverses Seal.
func (x *Box) Open(s, context string) (string, error) {
	s, ok := strings.CutPrefix(s, "v1:")
	if !ok {
		return "", ErrDecrypt
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return "", ErrDecrypt
	}
	out, err := x.OpenBytes(b, context)
	return string(out), err
}

// Sign returns a short MAC of s.
func (x *Box) Sign(s string) string {
	h := hmac.New(sha256.New, x.mac)
	h.Write([]byte(s))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil)[:24])
}

// Verify checks a MAC made by Sign.
func (x *Box) Verify(s, sig string) bool { return hmac.Equal([]byte(x.Sign(s)), []byte(sig)) }

// Token returns a random URL-safe token of n bytes.
func Token(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Hash is how tokens are stored: only their digest is kept.
func Hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}
