// Copyright 2026 Sneat
package facade4ovdb

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/dal-go/dalgo/adapters/dalgo2memory"
	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/sneat-go-core/facade"
)

func TestNewDeviceAuthServiceFromRuntimeConfiguration(t *testing.T) {
	ctx := facade.WithSneatDB(context.Background(), dalgo2memory.New(dalgo2memory.FirestoreProfile()))
	t.Setenv(const4ovdb.EnvDeviceAuthPepper, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	t.Setenv(const4ovdb.EnvDeviceAuthPublicOrigin, "")
	if _, err := NewDeviceAuthService(ctx); err != nil {
		t.Fatal(err)
	}
	t.Setenv(const4ovdb.EnvDeviceAuthPublicOrigin, "https://login.openvaultdb.test")
	if _, err := NewDeviceAuthService(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestNewDeviceAuthServiceRejectsBadRuntimeConfiguration(t *testing.T) {
	ctx := facade.WithSneatDB(context.Background(), dalgo2memory.New(dalgo2memory.FirestoreProfile()))
	t.Setenv(const4ovdb.EnvDeviceAuthPepper, "bad")
	if _, err := NewDeviceAuthService(ctx); err == nil || !strings.Contains(err.Error(), const4ovdb.EnvDeviceAuthPepper) {
		t.Fatalf("bad pepper error = %v", err)
	}

	providerErr := errors.New("database unavailable")
	ctx = facade.WithSneatDBProvider(context.Background(), func(context.Context) (dal.DB, error) {
		return nil, providerErr
	})
	if _, err := NewDeviceAuthService(ctx); !errors.Is(err, providerErr) {
		t.Fatalf("database provider error = %v", err)
	}
}
