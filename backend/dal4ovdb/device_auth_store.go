// Copyright 2026 Sneat
package dal4ovdb

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
)

const (
	deviceAuthorizationsCollection = "deviceAuthorizations"
	deviceUserCodesCollection      = "deviceUserCodes"
	deviceAccessTokensCollection   = "accessTokens"
)

type DeviceAuthStore struct{ db dal.DB }

func NewDeviceAuthStore(db dal.DB) (*DeviceAuthStore, error) {
	if db == nil {
		return nil, errors.New("DALgo database is required")
	}
	return &DeviceAuthStore{db: db}, nil
}

func (s *DeviceAuthStore) CreateAuthorization(
	ctx context.Context,
	authorizationID, userCodeLookupID string,
	authorization *deviceauth4ovdb.Authorization,
	ref *deviceauth4ovdb.UserCodeRef,
) error {
	if authorizationID == "" || userCodeLookupID == "" || authorization == nil || ref == nil {
		return errors.New("authorization identity, data, and user-code reference are required")
	}
	if err := authorization.Validate(); err != nil {
		return err
	}
	if err := ref.Validate(); err != nil {
		return err
	}
	if ref.AuthorizationID != authorizationID || !ref.ExpiresAt.Equal(authorization.ExpiresAt) {
		return errors.New("user-code reference does not match the authorization")
	}
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		if exists, err := recordExists(ctx, tx, authorizationKey(authorizationID), &deviceauth4ovdb.Authorization{}); err != nil {
			return err
		} else if exists {
			return deviceauth4ovdb.ErrLookupCollision
		}
		if exists, err := recordExists(ctx, tx, userCodeKey(userCodeLookupID), &deviceauth4ovdb.UserCodeRef{}); err != nil {
			return err
		} else if exists {
			return deviceauth4ovdb.ErrLookupCollision
		}
		if err := tx.Set(ctx, record.NewRecordWithData(authorizationKey(authorizationID), authorization)); err != nil {
			return err
		}
		return tx.Set(ctx, record.NewRecordWithData(userCodeKey(userCodeLookupID), ref))
	})
}

func (s *DeviceAuthStore) GetAuthorizationByUserCode(ctx context.Context, userCodeLookupID string) (*deviceauth4ovdb.Authorization, error) {
	ref := new(deviceauth4ovdb.UserCodeRef)
	if err := s.db.Get(ctx, record.NewRecordWithData(userCodeKey(userCodeLookupID), ref)); err != nil {
		return nil, mapDeviceAuthorizationNotFound(err)
	}
	if err := ref.Validate(); err != nil {
		return nil, fmt.Errorf("invalid stored user-code reference: %w", err)
	}
	authorization := new(deviceauth4ovdb.Authorization)
	if err := s.db.Get(ctx, record.NewRecordWithData(authorizationKey(ref.AuthorizationID), authorization)); err != nil {
		return nil, mapDeviceAuthorizationNotFound(err)
	}
	if err := authorization.Validate(); err != nil {
		return nil, fmt.Errorf("invalid stored device authorization: %w", err)
	}
	return cloneDeviceAuthorization(authorization), nil
}

func (s *DeviceAuthStore) DecideAuthorization(
	ctx context.Context,
	userCodeLookupID, userID string,
	decision deviceauth4ovdb.Decision,
	now time.Time,
) error {
	var expired bool
	err := s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		expired = false
		ref := new(deviceauth4ovdb.UserCodeRef)
		if err := tx.Get(ctx, record.NewRecordWithData(userCodeKey(userCodeLookupID), ref)); err != nil {
			return mapDeviceAuthorizationNotFound(err)
		}
		authorization := new(deviceauth4ovdb.Authorization)
		authorizationRecord := record.NewRecordWithData(authorizationKey(ref.AuthorizationID), authorization)
		if err := tx.Get(ctx, authorizationRecord); err != nil {
			return mapDeviceAuthorizationNotFound(err)
		}
		if !now.Before(authorization.ExpiresAt) || authorization.Status == deviceauth4ovdb.AuthorizationExpired {
			authorization.Status = deviceauth4ovdb.AuthorizationExpired
			expired = true // reported once the status is stored
			return tx.Set(ctx, authorizationRecord)
		}
		if authorization.Status != deviceauth4ovdb.AuthorizationPending {
			return deviceauth4ovdb.ErrAuthorizationDecided
		}
		authorization.UserID = userID
		authorization.DecidedAt = timePointer(now)
		if decision == deviceauth4ovdb.DecisionApprove {
			authorization.Status = deviceauth4ovdb.AuthorizationApproved
		} else {
			authorization.Status = deviceauth4ovdb.AuthorizationDenied
		}
		return tx.Set(ctx, authorizationRecord)
	})
	if err == nil && expired {
		return deviceauth4ovdb.ErrAuthorizationExpired
	}
	return err
}

func (s *DeviceAuthStore) ExchangeAuthorization(
	ctx context.Context,
	authorizationID, accessTokenID, clientID string,
	token *deviceauth4ovdb.AccessToken,
	now time.Time,
) (result deviceauth4ovdb.ExchangeResult, err error) {
	err = s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		// A retry must not return the token that an earlier attempt was to issue.
		result = deviceauth4ovdb.ExchangeResult{Outcome: deviceauth4ovdb.ExchangeInvalid}
		authorization := new(deviceauth4ovdb.Authorization)
		authorizationRecord := record.NewRecordWithData(authorizationKey(authorizationID), authorization)
		if getErr := tx.Get(ctx, authorizationRecord); getErr != nil {
			if record.IsNotFound(getErr) {
				return nil
			}
			return getErr
		}
		if authorization.ClientID != clientID {
			return nil
		}
		if !now.Before(authorization.ExpiresAt) || authorization.Status == deviceauth4ovdb.AuthorizationExpired {
			authorization.Status = deviceauth4ovdb.AuthorizationExpired
			result.Outcome = deviceauth4ovdb.ExchangeExpired
			return tx.Set(ctx, authorizationRecord)
		}
		switch authorization.Status {
		case deviceauth4ovdb.AuthorizationPending:
			if authorization.LastPollAt != nil && now.Before(authorization.LastPollAt.Add(time.Duration(authorization.PollIntervalSeconds)*time.Second)) {
				authorization.PollIntervalSeconds = min(authorization.PollIntervalSeconds+5, 60)
				authorization.LastPollAt = timePointer(now)
				result.Outcome = deviceauth4ovdb.ExchangeSlowDown
			} else {
				authorization.LastPollAt = timePointer(now)
				result.Outcome = deviceauth4ovdb.ExchangePending
			}
			return tx.Set(ctx, authorizationRecord)
		case deviceauth4ovdb.AuthorizationDenied:
			result.Outcome = deviceauth4ovdb.ExchangeDenied
			return nil
		case deviceauth4ovdb.AuthorizationConsumed:
			result.Outcome = deviceauth4ovdb.ExchangeConsumed
			return nil
		case deviceauth4ovdb.AuthorizationApproved:
			if token == nil {
				return errors.New("access token is required for an approved authorization")
			}
			if exists, existsErr := recordExists(ctx, tx, accessTokenKey(accessTokenID), &deviceauth4ovdb.AccessToken{}); existsErr != nil {
				return existsErr
			} else if exists {
				return deviceauth4ovdb.ErrLookupCollision
			}
			token.AuthorizationID = authorizationID
			token.ClientID = authorization.ClientID
			token.UserID = authorization.UserID
			token.Device = authorization.Device
			token.Scopes = append([]string(nil), authorization.Scopes...)
			if validateErr := token.Validate(); validateErr != nil {
				return validateErr
			}
			authorization.Status = deviceauth4ovdb.AuthorizationConsumed
			authorization.ConsumedAt = timePointer(now)
			if setErr := tx.Set(ctx, authorizationRecord); setErr != nil {
				return setErr
			}
			if setErr := tx.Set(ctx, record.NewRecordWithData(accessTokenKey(accessTokenID), token)); setErr != nil {
				return setErr
			}
			result.Outcome = deviceauth4ovdb.ExchangeIssued
			result.Token = cloneAccessToken(token)
			return nil
		default:
			return nil
		}
	})
	return result, err
}

func (s *DeviceAuthStore) GetAccessToken(ctx context.Context, accessTokenID string, now time.Time) (*deviceauth4ovdb.AccessToken, error) {
	token := new(deviceauth4ovdb.AccessToken)
	if err := s.db.Get(ctx, record.NewRecordWithData(accessTokenKey(accessTokenID), token)); err != nil {
		if record.IsNotFound(err) {
			return nil, deviceauth4ovdb.ErrInvalidToken
		}
		return nil, err
	}
	if token.RevokedAt != nil || !now.Before(token.ExpiresAt) {
		return nil, deviceauth4ovdb.ErrInvalidToken
	}
	if err := token.Validate(); err != nil {
		return nil, fmt.Errorf("invalid stored access token: %w", err)
	}
	return cloneAccessToken(token), nil
}

func (s *DeviceAuthStore) GetAccessTokenByDeviceID(ctx context.Context, deviceID string) (*deviceauth4ovdb.StoredAccessToken, error) {
	if deviceID == "" {
		return nil, deviceauth4ovdb.ErrAuthorizedDeviceNotFound
	}
	items, err := s.queryAccessTokens(ctx, "deviceId", deviceID, 2)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, deviceauth4ovdb.ErrAuthorizedDeviceNotFound
	}
	if len(items) > 1 {
		return nil, errors.New("duplicate authorized device identity")
	}
	return &items[0], nil
}

func (s *DeviceAuthStore) ListAccessTokens(ctx context.Context, userID string, limit int) ([]deviceauth4ovdb.StoredAccessToken, error) {
	if userID == "" || limit <= 0 {
		return nil, errors.New("user identity and positive limit are required")
	}
	return s.queryAccessTokens(ctx, "userId", userID, limit)
}

func (s *DeviceAuthStore) queryAccessTokens(ctx context.Context, field string, value any, limit int) ([]deviceauth4ovdb.StoredAccessToken, error) {
	collection := dal.NewCollectionRef(deviceAccessTokensCollection, "", globalRootKey())
	query := dal.From(collection).NewQuery().
		WhereField(field, dal.Equal, value).
		Limit(limit).
		SelectIntoRecord(func() record.Record {
			return record.NewRecordWithData(record.NewIncompleteKey(deviceAccessTokensCollection, reflect.String, globalRootKey()), new(deviceauth4ovdb.AccessToken))
		})
	records, err := dal.ExecuteQueryAndReadAllToRecords(ctx, query, s.db)
	if err != nil {
		return nil, err
	}
	items := make([]deviceauth4ovdb.StoredAccessToken, 0, len(records))
	for _, item := range records {
		token := item.Data().(*deviceauth4ovdb.AccessToken)
		if err := token.Validate(); err != nil {
			return nil, fmt.Errorf("invalid stored access token: %w", err)
		}
		items = append(items, deviceauth4ovdb.StoredAccessToken{ID: item.Key().ID.(string), Token: cloneAccessToken(token)})
	}
	return items, nil
}

func (s *DeviceAuthStore) RevokeAccessToken(ctx context.Context, accessTokenID string, now time.Time) error {
	err := s.updateAccessToken(ctx, accessTokenID, func(token *deviceauth4ovdb.AccessToken) (bool, error) {
		return revoke(token, now), nil
	})
	if record.IsNotFound(err) {
		return nil
	}
	return err
}

func (s *DeviceAuthStore) RevokeAccessTokenForUser(ctx context.Context, accessTokenID, userID string, now time.Time) error {
	if accessTokenID == "" || userID == "" {
		return deviceauth4ovdb.ErrAuthorizedDeviceNotFound
	}
	err := s.updateAccessToken(ctx, accessTokenID, func(token *deviceauth4ovdb.AccessToken) (bool, error) {
		if token.UserID != userID {
			return false, deviceauth4ovdb.ErrAuthorizedDeviceNotFound
		}
		return revoke(token, now), nil
	})
	if record.IsNotFound(err) {
		return deviceauth4ovdb.ErrAuthorizedDeviceNotFound
	}
	return err
}

func (s *DeviceAuthStore) TouchAccessToken(ctx context.Context, accessTokenID string, now time.Time) error {
	err := s.updateAccessToken(ctx, accessTokenID, func(token *deviceauth4ovdb.AccessToken) (bool, error) {
		if token.RevokedAt != nil || !now.Before(token.ExpiresAt) {
			return false, deviceauth4ovdb.ErrInvalidToken
		}
		token.LastUsedAt = timePointer(now)
		return true, nil
	})
	if record.IsNotFound(err) {
		return deviceauth4ovdb.ErrInvalidToken
	}
	return err
}

// revoke marks the token revoked, keeping the time of an earlier revocation.
func revoke(token *deviceauth4ovdb.AccessToken, now time.Time) (changed bool) {
	if token.RevokedAt != nil {
		return false
	}
	token.RevokedAt = timePointer(now)
	return true
}

// updateAccessToken stores the token when change reports that it was changed.
func (s *DeviceAuthStore) updateAccessToken(ctx context.Context, accessTokenID string, change func(token *deviceauth4ovdb.AccessToken) (changed bool, err error)) error {
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		token := new(deviceauth4ovdb.AccessToken)
		tokenRecord := record.NewRecordWithData(accessTokenKey(accessTokenID), token)
		if err := tx.Get(ctx, tokenRecord); err != nil {
			return err
		}
		if changed, err := change(token); err != nil || !changed {
			return err
		}
		return tx.Set(ctx, tokenRecord)
	})
}

func authorizationKey(id string) *record.Key {
	return globalKey(deviceAuthorizationsCollection, id)
}

func userCodeKey(id string) *record.Key {
	return globalKey(deviceUserCodesCollection, id)
}

func accessTokenKey(id string) *record.Key {
	return globalKey(deviceAccessTokensCollection, id)
}

func recordExists(ctx context.Context, tx dal.ReadwriteTransaction, key *record.Key, data any) (bool, error) {
	err := tx.Get(ctx, record.NewRecordWithData(key, data))
	if err == nil {
		return true, nil
	}
	if record.IsNotFound(err) {
		return false, nil
	}
	return false, err
}

func mapDeviceAuthorizationNotFound(err error) error {
	if record.IsNotFound(err) {
		return deviceauth4ovdb.ErrAuthorizationNotFound
	}
	return err
}

func cloneDeviceAuthorization(value *deviceauth4ovdb.Authorization) *deviceauth4ovdb.Authorization {
	if value == nil {
		return nil
	}
	clone := *value
	clone.Scopes = append([]string(nil), value.Scopes...)
	if value.DecidedAt != nil {
		clone.DecidedAt = timePointer(*value.DecidedAt)
	}
	if value.ConsumedAt != nil {
		clone.ConsumedAt = timePointer(*value.ConsumedAt)
	}
	if value.LastPollAt != nil {
		clone.LastPollAt = timePointer(*value.LastPollAt)
	}
	return &clone
}

func cloneAccessToken(value *deviceauth4ovdb.AccessToken) *deviceauth4ovdb.AccessToken {
	if value == nil {
		return nil
	}
	clone := *value
	clone.Scopes = append([]string(nil), value.Scopes...)
	if value.RevokedAt != nil {
		clone.RevokedAt = timePointer(*value.RevokedAt)
	}
	if value.LastUsedAt != nil {
		clone.LastUsedAt = timePointer(*value.LastUsedAt)
	}
	return &clone
}

func timePointer(value time.Time) *time.Time {
	copy := value
	return &copy
}

var _ deviceauth4ovdb.Store = (*DeviceAuthStore)(nil)
