// Copyright 2026 Sneat
// Package deviceauth4ovdb implements OpenVaultDB device authorization.
package deviceauth4ovdb

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	ClientIDOvdbCLI  = "ovdb-cli"
	ScopeAccountRead = "account:read"
	// ScopeDatabasesRead permits read-only access to database registration
	// metadata in Spaces the token subject currently belongs to. It never
	// grants access to database records or provider credentials.
	ScopeDatabasesRead = "databases:read"
	// ScopeDemoWrite permits creating and ending an expiring local Listus demo
	// session. It grants no access to database records outside that session.
	ScopeDemoWrite = "demo:write"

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
	ErrAuthorizationNotFound    = errors.New("device authorization not found")
	ErrAuthorizationExpired     = errors.New("device authorization expired")
	ErrAuthorizationDecided     = errors.New("device authorization already decided")
	ErrInvalidClient            = errors.New("invalid OAuth client")
	ErrInvalidScope             = errors.New("invalid OAuth scope")
	ErrInvalidDeviceInfo        = errors.New("invalid device metadata")
	ErrInvalidToken             = errors.New("invalid access token")
	ErrAuthorizedDeviceNotFound = errors.New("authorized device not found")
)

// DeviceInfo is optional, untrusted metadata supplied by the requesting CLI.
// It is displayed during consent and retained with the resulting grant.
type DeviceInfo struct {
	Name          string `json:"name,omitempty" firestore:"name,omitempty"`
	OS            string `json:"os,omitempty" firestore:"os,omitempty"`
	Arch          string `json:"arch,omitempty" firestore:"arch,omitempty"`
	ClientVersion string `json:"client_version,omitempty" firestore:"clientVersion,omitempty"`
}

func (v DeviceInfo) Normalize() DeviceInfo {
	v.Name = strings.TrimSpace(v.Name)
	v.OS = strings.TrimSpace(v.OS)
	v.Arch = strings.TrimSpace(v.Arch)
	v.ClientVersion = strings.TrimSpace(v.ClientVersion)
	return v
}

func (v DeviceInfo) Validate() error {
	v = v.Normalize()
	for name, value := range map[string]struct {
		text string
		max  int
	}{
		"device name":      {text: v.Name, max: 120},
		"operating system": {text: v.OS, max: 32},
		"architecture":     {text: v.Arch, max: 32},
		"client version":   {text: v.ClientVersion, max: 64},
	} {
		if utf8.RuneCountInString(value.text) > value.max {
			return fmt.Errorf("%s must be at most %d characters", name, value.max)
		}
		if strings.IndexFunc(value.text, unicode.IsControl) >= 0 {
			return fmt.Errorf("%s must not contain control characters", name)
		}
	}
	return nil
}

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
		AllowedScopes: []string{ScopeAccountRead, ScopeDatabasesRead, ScopeDemoWrite},
		// Keep old account-only credentials least-privileged. Catalogue access
		// requires an explicit re-login that requests databases:read.
		DefaultScopes:  []string{ScopeAccountRead},
		AccessTokenTTL: 365 * 24 * time.Hour,
	}, true
}

type Authorization struct {
	ClientID            string              `json:"clientId" firestore:"clientId"`
	Device              DeviceInfo          `json:"device,omitempty" firestore:"device,omitempty"`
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
	if err := v.Device.Validate(); err != nil {
		return fmt.Errorf("invalid device metadata: %w", err)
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
	DeviceID        string     `json:"deviceId,omitempty" firestore:"deviceId,omitempty"`
	ClientID        string     `json:"clientId" firestore:"clientId"`
	UserID          string     `json:"userId" firestore:"userId"`
	Device          DeviceInfo `json:"device,omitempty" firestore:"device,omitempty"`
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
	if err := v.Device.Validate(); err != nil {
		return fmt.Errorf("invalid device metadata: %w", err)
	}
	return nil
}

type StoredAccessToken struct {
	ID    string
	Token *AccessToken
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
	Device    DeviceInfo    `json:"device,omitempty"`
	Scopes    []ScopeDetail `json:"scopes"`
	ExpiresAt time.Time     `json:"expires_at"`
}

type AuthorizedDeviceStatus string

const (
	AuthorizedDeviceActive  AuthorizedDeviceStatus = "active"
	AuthorizedDeviceRevoked AuthorizedDeviceStatus = "revoked"
	AuthorizedDeviceExpired AuthorizedDeviceStatus = "expired"
)

type AuthorizedDevice struct {
	ID     string `json:"id"`
	Client struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"client"`
	Device       DeviceInfo             `json:"device,omitempty"`
	Scopes       []ScopeDetail          `json:"scopes"`
	AuthorizedAt time.Time              `json:"authorized_at"`
	LastUsedAt   *time.Time             `json:"last_used_at,omitempty"`
	ExpiresAt    time.Time              `json:"expires_at"`
	RevokedAt    *time.Time             `json:"revoked_at,omitempty"`
	Status       AuthorizedDeviceStatus `json:"status"`
	CanRevoke    bool                   `json:"can_revoke"`
}

type AuthorizedDevicesResponse struct {
	Devices []AuthorizedDevice `json:"devices"`
	HasMore bool               `json:"has_more"`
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
		case ScopeDatabasesRead:
			details[i] = ScopeDetail{Name: scope, Description: "Read database registration metadata in your Spaces; no records or credentials.", Risk: "low"}
		case ScopeDemoWrite:
			details[i] = ScopeDetail{
				Name:        scope,
				Description: "Create or repoint a dedicated demo Space to one-hour local database access, and end those demo sessions; it does not grant read-only catalogue or database-record access.",
				Risk:        "high",
			}
		default:
			return nil, fmt.Errorf("%w: %s", ErrInvalidScope, scope)
		}
	}
	return details, nil
}
