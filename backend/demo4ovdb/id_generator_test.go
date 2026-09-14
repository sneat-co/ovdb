package demo4ovdb

import (
	"bytes"
	"errors"
	"testing"
)

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("entropy unavailable") }

func TestRandomIDGeneratorProducesOpaque128BitID(t *testing.T) {
	id, err := (RandomIDGenerator{Reader: bytes.NewReader(bytes.Repeat([]byte{0xab}, 16))}).NewSessionID()
	if err != nil || id != "abababababababababababababababab" {
		t.Fatalf("id=%q err=%v", id, err)
	}
}

func TestNewRandomIDGeneratorProvidesDefaultEntropy(t *testing.T) {
	if _, err := NewRandomIDGenerator().NewSessionID(); err != nil {
		t.Fatal(err)
	}
}

func TestRandomIDGeneratorReturnsEntropyError(t *testing.T) {
	if _, err := (RandomIDGenerator{Reader: failingReader{}}).NewSessionID(); err == nil {
		t.Fatal("expected entropy error")
	}
}
