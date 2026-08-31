package connection4ovdb

import (
	"context"
	"crypto/subtle"
	"errors"
	"strings"
	"time"
)

const ConnectOperation = "connect_github_repository"

var (
	ErrSessionNotFound = errors.New("connection session not found")
	ErrSessionExpired  = errors.New("connection session expired")
	ErrSessionConsumed = errors.New("connection session already consumed")
	ErrSessionNonce    = errors.New("connection session nonce does not match")
	ErrSessionIdentity = errors.New("authenticated identity does not match connection session")
)

// Session binds a one-time GitHub callback to identities established by the
// calling backend. NonceHash is safe control metadata; the raw nonce is returned
// only once to the caller and is never persisted.
type Session struct {
	ID            string     `json:"id" firestore:"id"`
	ApplicationID string     `json:"applicationId" firestore:"applicationId"`
	UserID        string     `json:"userId" firestore:"userId"`
	SpaceID       string     `json:"spaceId" firestore:"spaceId"`
	Operation     string     `json:"operation" firestore:"operation"`
	NonceHash     []byte     `json:"-" firestore:"nonceHash"`
	ExpiresAt     time.Time  `json:"expiresAt" firestore:"expiresAt"`
	ConsumedAt    *time.Time `json:"consumedAt,omitempty" firestore:"consumedAt,omitempty"`
	CreatedAt     time.Time  `json:"createdAt" firestore:"createdAt"`
}

func (s Session) Validate() error {
	if strings.TrimSpace(s.ID) == "" || strings.TrimSpace(s.ApplicationID) == "" || strings.TrimSpace(s.UserID) == "" || strings.TrimSpace(s.SpaceID) == "" {
		return errors.New("session id, application id, user id, and Space id are required")
	}
	if s.Operation != ConnectOperation {
		return errors.New("invalid connection session operation")
	}
	if len(s.NonceHash) != 32 {
		return errors.New("session nonce hash must be SHA-256")
	}
	if s.CreatedAt.IsZero() || !s.ExpiresAt.After(s.CreatedAt) {
		return errors.New("session expiry must be after creation")
	}
	return nil
}

// SessionStore must atomically verify the digest, expiry, and unused state and
// set ConsumedAt. A Get followed by a Put is not a valid implementation.
type SessionStore interface {
	CreateSession(ctx context.Context, session *Session) error
	ConsumeSession(ctx context.Context, id string, nonceHash []byte, applicationID, userID string, now time.Time) (*Session, error)
}

// NonceHashMatches is provided for store implementations so comparison does
// not accidentally become timing-sensitive.
func NonceHashMatches(expected, actual []byte) bool {
	return len(expected) == 32 && len(actual) == 32 && subtle.ConstantTimeCompare(expected, actual) == 1
}
