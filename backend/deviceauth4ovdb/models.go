// Copyright 2026 Sneat
// Package deviceauth4ovdb implements OpenVaultDB device authorization.
package deviceauth4ovdb

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	ClientIDOvdbCLI  = "ovdb-cli"
	ScopeAccountRead = "account:read"

	DeviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"
)

type AuthorizationStatus string

const (
	AuthorizationPending  AuthorizationStatus = "pending"
	AuthorizationApproved AuthorizationStatus = "approved"
	AuthorizationDenied   AuthorizationStatus = "denied"
	AuthorizationConsumed AuthorizationStatus = "consumed"
	AuthorizationExpired  AuthorizationStatus = "expired"
)

type Decision string

const (
	DecisionApprove Decision = "approve"
	DecisionDeny    Decision = "deny"
)

var (
	ErrAuthorizationNotFound = errors.New("device authorization not found")
	ErrAuthorizationExpired  = errors.New("device authorization expired")
	ErrAuthorizationDecided  = errors.New("device authorization already decided")
	ErrInvalidClient         = errors.New("invalid OAuth client")
	ErrInvalidScope          = errors.New("invalid OAuth scope")
	ErrInvalidToken          = errors.New("invalid access token")
)

type Client struct {
	ID             string
	DisplayName    string
	AllowedScopes  []string
	DefaultScopes  []string
	AccessTokenTTL time.Duration
}

func RegisteredClient(id string) (Client, bool) {
	if id != ClientIDOvdbCLI {
		return Client{}, false
	}
	return Client{
		ID: id, DisplayName: "OpenVaultDB CLI",
		AllowedScopes:  []string{ScopeAccountRead},
		DefaultScopes:  []string{ScopeAccountRead},
		AccessTokenTTL: 365 * 24 * time.Hour,
	}, true
}

type Authorization struct {
	ClientID            string              `json:"clientId" firestore:"clientId"`
	Scopes              []string            `json:"scopes" firestore:"scopes"`
	Status              AuthorizationStatus `json:"status" firestore:"status"`
	UserID              string              `json:"userId,omitempty" firestore:"userId,omitempty"`
	CreatedAt           time.Time           `json:"createdAt" firestore:"createdAt"`
	ExpiresAt           time.Time           `json:"expiresAt" firestore:"expiresAt"`
	DecidedAt           *time.Time          `json:"decidedAt,omitempty" firestore:"decidedAt,omitempty"`
	ConsumedAt          *time.Time          `json:"consumedAt,omitempty" firestore:"consumedAt,omitempty"`
	LastPollAt          *time.Time          `json:"lastPollAt,omitempty" firestore:"lastPollAt,omitempty"`
	PollIntervalSeconds int                 `json:"pollIntervalSeconds" firestore:"pollIntervalSeconds"`
}

func (v Authorization) Validate() error {
	if _, ok := RegisteredClient(v.ClientID); !ok {
		return ErrInvalidClient
	}
	if len(v.Scopes) == 0 {
		return ErrInvalidScope
	}
	if v.Status == "" || v.CreatedAt.IsZero() || !v.ExpiresAt.After(v.CreatedAt) {
		return errors.New("authorization status and time window are required")
	}
	if v.PollIntervalSeconds <= 0 {
		return errors.New("authorization polling interval must be positive")
	}
	if (v.Status == AuthorizationApproved || v.Status == AuthorizationConsumed) && strings.TrimSpace(v.UserID) == "" {
		return errors.New("approved authorization requires a user id")
	}
	return nil
}

type UserCodeRef struct {
	AuthorizationID string    `json:"authorizationId" firestore:"authorizationId"`
	ExpiresAt       time.Time `json:"expiresAt" firestore:"expiresAt"`
}

func (v UserCodeRef) Validate() error {
	if strings.TrimSpace(v.AuthorizationID) == "" || v.ExpiresAt.IsZero() {
		return errors.New("user-code reference identity and expiry are required")
	}
	return nil
}

type AccessToken struct {
	AuthorizationID string     `json:"authorizationId" firestore:"authorizationId"`
	ClientID        string     `json:"clientId" firestore:"clientId"`
	UserID          string     `json:"userId" firestore:"userId"`
	Scopes          []string   `json:"scopes" firestore:"scopes"`
	CreatedAt       time.Time  `json:"createdAt" firestore:"createdAt"`
	ExpiresAt       time.Time  `json:"expiresAt" firestore:"expiresAt"`
	RevokedAt       *time.Time `json:"revokedAt,omitempty" firestore:"revokedAt,omitempty"`
	LastUsedAt      *time.Time `json:"lastUsedAt,omitempty" firestore:"lastUsedAt,omitempty"`
}

func (v AccessToken) Validate() error {
	if strings.TrimSpace(v.AuthorizationID) == "" || strings.TrimSpace(v.UserID) == "" {
		return errors.New("access token authorization and user ids are required")
	}
	if _, ok := RegisteredClient(v.ClientID); !ok {
		return ErrInvalidClient
	}
	if len(v.Scopes) == 0 || v.CreatedAt.IsZero() || !v.ExpiresAt.After(v.CreatedAt) {
		return errors.New("access token scopes and time window are required")
	}
	return nil
}

type ExchangeOutcome string

const (
	ExchangeIssued   ExchangeOutcome = "issued"
	ExchangePending  ExchangeOutcome = "pending"
	ExchangeSlowDown ExchangeOutcome = "slow_down"
	ExchangeDenied   ExchangeOutcome = "denied"
	ExchangeExpired  ExchangeOutcome = "expired"
	ExchangeConsumed ExchangeOutcome = "consumed"
	ExchangeInvalid  ExchangeOutcome = "invalid"
)

type ExchangeResult struct {
	Outcome ExchangeOutcome
	Token   *AccessToken
}

type StartResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

type ScopeDetail struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Risk        string `json:"risk"`
}

type PreviewResponse struct {
	UserCode string `json:"user_code"`
	Client   struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"client"`
	Scopes    []ScopeDetail `json:"scopes"`
	ExpiresAt time.Time     `json:"expires_at"`
}

type TokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
	Scope       string `json:"scope"`
}

type UserInfoResponse struct {
	Subject   string    `json:"sub"`
	ClientID  string    `json:"client_id"`
	Scope     string    `json:"scope"`
	ExpiresAt time.Time `json:"expires_at"`
}

func scopeDetails(scopes []string) ([]ScopeDetail, error) {
	details := make([]ScopeDetail, len(scopes))
	for i, scope := range scopes {
		switch scope {
		case ScopeAccountRead:
			details[i] = ScopeDetail{Name: scope, Description: "Read your OpenVaultDB Cloud account identity.", Risk: "low"}
		default:
			return nil, fmt.Errorf("%w: %s", ErrInvalidScope, scope)
		}
	}
	return details, nil
}
