package demo4ovdb

import (
	"crypto/rand"
	"encoding/hex"
	"io"
)

// RandomIDGenerator produces opaque 128-bit session identifiers owned by the
// backend domain. It has no host dependency and never derives IDs from users,
// ports, or connector credentials.
type RandomIDGenerator struct{ Reader io.Reader }

func NewRandomIDGenerator() RandomIDGenerator { return RandomIDGenerator{Reader: rand.Reader} }

func (g RandomIDGenerator) NewSessionID() (string, error) {
	reader := g.Reader
	if reader == nil {
		reader = rand.Reader
	}
	bytes := make([]byte, 16)
	if _, err := io.ReadFull(reader, bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}
