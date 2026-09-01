// Copyright 2026 Sneat
package deviceauth4ovdb

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	defaultAuthorizationTTL = 10 * time.Minute
	defaultPollInterval     = 5 * time.Second
	authorizedDevicesLimit  = 100
	legacyDeviceSearchLimit = 500
	maxUserCodeAttempts     = 5
	userCodeAlphabet        = "BCDFGHJKLMNPQRSTVWXYZ23456789"
)

var ErrLookupCollision = errors.New("device authorization lookup collision")

type Store interface {
	CreateAuthorization(ctx context.Context, authorizationID, userCodeLookupID string, authorization *Authorization, ref *UserCodeRef) error
	GetAuthorizationByUserCode(ctx context.Context, userCodeLookupID string) (*Authorization, error)
	DecideAuthorization(ctx context.Context, userCodeLookupID, userID string, decision Decision, now time.Time) error
	ExchangeAuthorization(ctx context.Context, authorizationID, accessTokenID, clientID string, token *AccessToken, now time.Time) (ExchangeResult, error)
	GetAccessToken(ctx context.Context, accessTokenID string, now time.Time) (*AccessToken, error)
	GetAccessTokenByDeviceID(ctx context.Context, deviceID string) (*StoredAccessToken, error)
	ListAccessTokens(ctx context.Context, userID string, limit int) ([]StoredAccessToken, error)
	RevokeAccessToken(ctx context.Context, accessTokenID string, now time.Time) error
	RevokeAccessTokenForUser(ctx context.Context, accessTokenID, userID string, now time.Time) error
	TouchAccessToken(ctx context.Context, accessTokenID string, now time.Time) error
}

type Config struct {
	Pepper       []byte
	PublicOrigin string
	Now          func() time.Time
	Random       io.Reader
}

type Service struct {
	store        Store
	pepper       []byte
	publicOrigin string
	now          func() time.Time
	random       io.Reader
}

func NewService(store Store, config Config) (*Service, error) {
	if store == nil {
		return nil, errors.New("device authorization store is required")
	}
	if len(config.Pepper) < 32 {
		return nil, errors.New("device authorization pepper must contain at least 32 bytes")
	}
	origin, err := url.Parse(strings.TrimSpace(config.PublicOrigin))
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return nil, errors.New("device authorization public origin must be an absolute HTTPS origin")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.Random == nil {
		config.Random = rand.Reader
	}
	return &Service{
		store: store, pepper: append([]byte(nil), config.Pepper...),
		publicOrigin: strings.TrimSuffix(origin.String(), "/"), now: config.Now, random: config.Random,
	}, nil
}

func DecodePepper(encoded string) ([]byte, error) {
	pepper, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, errors.New("device authorization pepper must be standard base64")
	}
	if len(pepper) < 32 {
		return nil, errors.New("device authorization pepper must decode to at least 32 bytes")
	}
	return pepper, nil
}

func (s *Service) Start(ctx context.Context, clientID string, requestedScopes []string, device DeviceInfo) (StartResponse, error) {
	client, ok := RegisteredClient(strings.TrimSpace(clientID))
	if !ok {
		return StartResponse{}, ErrInvalidClient
	}
	scopes, err := resolveScopes(client, requestedScopes)
	if err != nil {
		return StartResponse{}, err
	}
	device = device.Normalize()
	if err = device.Validate(); err != nil {
		return StartResponse{}, fmt.Errorf("%w: %v", ErrInvalidDeviceInfo, err)
	}
	now := s.now().UTC()
	expiresAt := now.Add(defaultAuthorizationTTL)
	for attempt := 0; attempt < maxUserCodeAttempts; attempt++ {
		deviceCode, randomErr := s.randomSecret(32, "")
		if randomErr != nil {
			return StartResponse{}, randomErr
		}
		userCode, randomErr := s.randomUserCode()
		if randomErr != nil {
			return StartResponse{}, randomErr
		}
		authorizationID := s.lookupID("device", deviceCode)
		userCodeLookupID := s.lookupID("user", normalizeUserCode(userCode))
		authorization := &Authorization{
			ClientID: client.ID, Device: device, Scopes: scopes, Status: AuthorizationPending,
			CreatedAt: now, ExpiresAt: expiresAt, PollIntervalSeconds: int(defaultPollInterval / time.Second),
		}
		ref := &UserCodeRef{AuthorizationID: authorizationID, ExpiresAt: expiresAt}
		if err = s.store.CreateAuthorization(ctx, authorizationID, userCodeLookupID, authorization, ref); err != nil {
			if errors.Is(err, ErrLookupCollision) {
				continue
			}
			return StartResponse{}, err
		}
		verificationURI := s.publicOrigin + "/device"
		return StartResponse{
			DeviceCode: deviceCode, UserCode: formatUserCode(userCode),
			VerificationURI:         verificationURI,
			VerificationURIComplete: verificationURI + "?user_code=" + url.QueryEscape(formatUserCode(userCode)),
			ExpiresIn:               int(defaultAuthorizationTTL / time.Second), Interval: int(defaultPollInterval / time.Second),
		}, nil
	}
	return StartResponse{}, errors.New("could not allocate a unique device authorization code")
}

func (s *Service) Preview(ctx context.Context, rawUserCode string) (PreviewResponse, error) {
	userCode := normalizeUserCode(rawUserCode)
	if len(userCode) != 8 {
		return PreviewResponse{}, ErrAuthorizationNotFound
	}
	authorization, err := s.store.GetAuthorizationByUserCode(ctx, s.lookupID("user", userCode))
	if err != nil {
		return PreviewResponse{}, err
	}
	if !s.now().UTC().Before(authorization.ExpiresAt) || authorization.Status == AuthorizationExpired {
		return PreviewResponse{}, ErrAuthorizationExpired
	}
	if authorization.Status != AuthorizationPending {
		return PreviewResponse{}, ErrAuthorizationDecided
	}
	client, ok := RegisteredClient(authorization.ClientID)
	if !ok {
		return PreviewResponse{}, ErrInvalidClient
	}
	details, err := scopeDetails(authorization.Scopes)
	if err != nil {
		return PreviewResponse{}, err
	}
	response := PreviewResponse{UserCode: formatUserCode(userCode), Scopes: details, ExpiresAt: authorization.ExpiresAt}
	response.Client.ID = client.ID
	response.Client.Name = client.DisplayName
	response.Device = authorization.Device
	return response, nil
}

func (s *Service) Decide(ctx context.Context, rawUserCode, userID string, decision Decision) error {
	userCode := normalizeUserCode(rawUserCode)
	if len(userCode) != 8 || strings.TrimSpace(userID) == "" {
		return ErrAuthorizationNotFound
	}
	if decision != DecisionApprove && decision != DecisionDeny {
		return errors.New("invalid device authorization decision")
	}
	return s.store.DecideAuthorization(ctx, s.lookupID("user", userCode), userID, decision, s.now().UTC())
}

func (s *Service) Exchange(ctx context.Context, clientID, deviceCode string) (TokenResponse, ExchangeOutcome, error) {
	if _, ok := RegisteredClient(clientID); !ok {
		return TokenResponse{}, ExchangeInvalid, ErrInvalidClient
	}
	if strings.TrimSpace(deviceCode) == "" {
		return TokenResponse{}, ExchangeInvalid, ErrAuthorizationNotFound
	}
	rawToken, err := s.randomSecret(32, "ovdb_")
	if err != nil {
		return TokenResponse{}, ExchangeInvalid, err
	}
	now := s.now().UTC()
	client, _ := RegisteredClient(clientID)
	authorizationID := s.lookupID("device", deviceCode)
	token := &AccessToken{
		DeviceID: s.deviceID(authorizationID), ClientID: clientID,
		CreatedAt: now, ExpiresAt: now.Add(client.AccessTokenTTL),
	}
	result, err := s.store.ExchangeAuthorization(
		ctx, authorizationID, s.lookupID("token", rawToken), clientID, token, now,
	)
	if err != nil {
		return TokenResponse{}, ExchangeInvalid, err
	}
	if result.Outcome != ExchangeIssued || result.Token == nil {
		return TokenResponse{}, result.Outcome, nil
	}
	return TokenResponse{
		AccessToken: rawToken, TokenType: "Bearer",
		ExpiresIn: int(result.Token.ExpiresAt.Sub(now) / time.Second), Scope: strings.Join(result.Token.Scopes, " "),
	}, ExchangeIssued, nil
}

func (s *Service) Authenticate(ctx context.Context, rawToken string) (UserInfoResponse, error) {
	if strings.TrimSpace(rawToken) == "" {
		return UserInfoResponse{}, ErrInvalidToken
	}
	now := s.now().UTC()
	tokenID := s.lookupID("token", rawToken)
	token, err := s.store.GetAccessToken(ctx, tokenID, now)
	if err != nil {
		return UserInfoResponse{}, err
	}
	if err = s.store.TouchAccessToken(ctx, tokenID, now); err != nil {
		return UserInfoResponse{}, err
	}
	return UserInfoResponse{
		Subject: token.UserID, ClientID: token.ClientID,
		Scope: strings.Join(token.Scopes, " "), ExpiresAt: token.ExpiresAt,
	}, nil
}

func (s *Service) Revoke(ctx context.Context, rawToken string) error {
	if strings.TrimSpace(rawToken) == "" {
		return nil
	}
	return s.store.RevokeAccessToken(ctx, s.lookupID("token", rawToken), s.now().UTC())
}

func (s *Service) ListAuthorizedDevices(ctx context.Context, userID string) (AuthorizedDevicesResponse, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return AuthorizedDevicesResponse{}, ErrAuthorizedDeviceNotFound
	}
	stored, err := s.store.ListAccessTokens(ctx, userID, authorizedDevicesLimit+1)
	if err != nil {
		return AuthorizedDevicesResponse{}, err
	}
	sort.Slice(stored, func(i, j int) bool {
		return stored[i].Token.CreatedAt.After(stored[j].Token.CreatedAt)
	})
	response := AuthorizedDevicesResponse{HasMore: len(stored) > authorizedDevicesLimit}
	if response.HasMore {
		stored = stored[:authorizedDevicesLimit]
	}
	response.Devices = make([]AuthorizedDevice, 0, len(stored))
	now := s.now().UTC()
	for _, item := range stored {
		device, mapErr := s.authorizedDevice(item.Token, now)
		if mapErr != nil {
			return AuthorizedDevicesResponse{}, mapErr
		}
		response.Devices = append(response.Devices, device)
	}
	return response, nil
}

func (s *Service) RevokeAuthorizedDevice(ctx context.Context, userID, deviceID string) error {
	userID = strings.TrimSpace(userID)
	deviceID = strings.TrimSpace(deviceID)
	if userID == "" || !strings.HasPrefix(deviceID, "dvc_") {
		return ErrAuthorizedDeviceNotFound
	}
	stored, err := s.store.GetAccessTokenByDeviceID(ctx, deviceID)
	if err == nil {
		if stored.Token == nil || stored.Token.UserID != userID {
			return ErrAuthorizedDeviceNotFound
		}
		return s.store.RevokeAccessTokenForUser(ctx, stored.ID, userID, s.now().UTC())
	}
	if !errors.Is(err, ErrAuthorizedDeviceNotFound) {
		return err
	}

	// Tokens issued before device IDs were persisted remain revocable. Their
	// public ID is deterministically derived from the authorization lookup ID;
	// the internal token lookup ID never leaves the backend.
	legacy, err := s.store.ListAccessTokens(ctx, userID, legacyDeviceSearchLimit)
	if err != nil {
		return err
	}
	for _, item := range legacy {
		if item.Token == nil || item.Token.DeviceID != "" {
			continue
		}
		if hmac.Equal([]byte(s.deviceID(item.Token.AuthorizationID)), []byte(deviceID)) {
			return s.store.RevokeAccessTokenForUser(ctx, item.ID, userID, s.now().UTC())
		}
	}
	return ErrAuthorizedDeviceNotFound
}

func (s *Service) authorizedDevice(token *AccessToken, now time.Time) (AuthorizedDevice, error) {
	if token == nil {
		return AuthorizedDevice{}, errors.New("stored access token is required")
	}
	client, ok := RegisteredClient(token.ClientID)
	if !ok {
		return AuthorizedDevice{}, ErrInvalidClient
	}
	details, err := scopeDetails(token.Scopes)
	if err != nil {
		return AuthorizedDevice{}, err
	}
	deviceID := token.DeviceID
	if deviceID == "" {
		deviceID = s.deviceID(token.AuthorizationID)
	}
	response := AuthorizedDevice{
		ID: deviceID, Device: token.Device, Scopes: details,
		AuthorizedAt: token.CreatedAt, LastUsedAt: token.LastUsedAt,
		ExpiresAt: token.ExpiresAt, RevokedAt: token.RevokedAt,
	}
	response.Client.ID = client.ID
	response.Client.Name = client.DisplayName
	switch {
	case token.RevokedAt != nil:
		response.Status = AuthorizedDeviceRevoked
	case !now.Before(token.ExpiresAt):
		response.Status = AuthorizedDeviceExpired
	default:
		response.Status = AuthorizedDeviceActive
		response.CanRevoke = true
	}
	return response, nil
}

func (s *Service) deviceID(authorizationID string) string {
	mac := hmac.New(sha256.New, s.pepper)
	_, _ = io.WriteString(mac, "ovdb-authorized-device-v1\x00")
	_, _ = io.WriteString(mac, authorizationID)
	return "dvc_" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Service) lookupID(kind, secret string) string {
	mac := hmac.New(sha256.New, s.pepper)
	_, _ = io.WriteString(mac, "ovdb-device-auth-v1\x00")
	_, _ = io.WriteString(mac, kind)
	_, _ = io.WriteString(mac, "\x00")
	_, _ = io.WriteString(mac, secret)
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Service) randomSecret(byteCount int, prefix string) (string, error) {
	bytes := make([]byte, byteCount)
	if _, err := io.ReadFull(s.random, bytes); err != nil {
		return "", fmt.Errorf("generate device authorization secret: %w", err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(bytes), nil
}

func (s *Service) randomUserCode() (string, error) {
	randomBytes := make([]byte, 8)
	if _, err := io.ReadFull(s.random, randomBytes); err != nil {
		return "", fmt.Errorf("generate device user code: %w", err)
	}
	code := make([]byte, len(randomBytes))
	for i, value := range randomBytes {
		code[i] = userCodeAlphabet[int(value)%len(userCodeAlphabet)]
	}
	return string(code), nil
}

func resolveScopes(client Client, requested []string) ([]string, error) {
	if len(requested) == 0 {
		requested = client.DefaultScopes
	}
	allowed := make(map[string]struct{}, len(client.AllowedScopes))
	for _, scope := range client.AllowedScopes {
		allowed[scope] = struct{}{}
	}
	unique := make(map[string]struct{}, len(requested))
	for _, scope := range requested {
		scope = strings.TrimSpace(scope)
		if _, ok := allowed[scope]; !ok {
			return nil, fmt.Errorf("%w: %s", ErrInvalidScope, scope)
		}
		unique[scope] = struct{}{}
	}
	if len(unique) == 0 {
		return nil, ErrInvalidScope
	}
	resolved := make([]string, 0, len(unique))
	for scope := range unique {
		resolved = append(resolved, scope)
	}
	sort.Strings(resolved)
	return resolved, nil
}

func normalizeUserCode(raw string) string {
	var normalized strings.Builder
	for _, char := range strings.ToUpper(raw) {
		if (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') {
			normalized.WriteRune(char)
		}
	}
	return normalized.String()
}

func formatUserCode(raw string) string {
	normalized := normalizeUserCode(raw)
	if len(normalized) <= 4 {
		return normalized
	}
	return normalized[:4] + "-" + normalized[4:]
}
