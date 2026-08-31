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
	if NonceHashMatches(make([]byte, 31), make([]byte, 31)) {
		t.Fatal("non-SHA-256 digests must not match")
	}
	tests := []struct {
		name   string
		mutate func(*Session)
	}{
		{name: "id", mutate: func(s *Session) { s.ID = "" }},
		{name: "application", mutate: func(s *Session) { s.ApplicationID = "" }},
		{name: "user", mutate: func(s *Session) { s.UserID = "" }},
		{name: "Space", mutate: func(s *Session) { s.SpaceID = "" }},
		{name: "operation", mutate: func(s *Session) { s.Operation = "export" }},
		{name: "nonce", mutate: func(s *Session) { s.NonceHash = make([]byte, 31) }},
		{name: "created", mutate: func(s *Session) { s.CreatedAt = time.Time{} }},
		{name: "expiry", mutate: func(s *Session) { s.ExpiresAt = s.CreatedAt }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			candidate := session
			test.mutate(&candidate)
			if err := candidate.Validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}
