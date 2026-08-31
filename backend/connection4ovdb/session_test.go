package connection4ovdb

import (
	"testing"
	"time"
)

func TestSessionValidateAndNonceComparison(t *testing.T) {
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	session := Session{
		ID: "session", ApplicationID: "sneat.app", UserID: "user", SpaceID: "space",
		Operation: ConnectOperation, NonceHash: make([]byte, 32), CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute),
	}
	if err := session.Validate(); err != nil {
		t.Fatal(err)
	}
	if !NonceHashMatches(make([]byte, 32), make([]byte, 32)) {
		t.Fatal("equal SHA-256 digests should match")
	}
	different := make([]byte, 32)
	different[31] = 1
	if NonceHashMatches(make([]byte, 32), different) {
		t.Fatal("different SHA-256 digests must not match")
	}
}
