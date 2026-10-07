package facade4ovdb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dal-go/dalgo/adapters/dalgo2memory"
	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/ovdb/backend/sandbox4ovdb"
	"github.com/sneat-co/sneat-go-core/facade"
)

func TestWritableSandboxAdapterDeniesAllOperationsBeforeServiceForInvalidIdentity(t *testing.T) {
	a := &writableSandboxAdapter{}
	for _, tc := range []struct {
		name, owner string
		ctx         context.Context
	}{
		{"no identity", "user-a", context.Background()},
		{"empty owner", "", facade.NewContextWithUserID(context.Background(), "user-a")},
		{"different owner", "user-b", facade.NewContextWithUserID(context.Background(), "user-a")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, createErr := a.Create(tc.ctx, tc.owner, "req_1")
			_, getErr := a.Get(tc.ctx, tc.owner)
			deleteErr := a.Delete(tc.ctx, tc.owner)
			_, queryErr := a.Execute(tc.ctx, tc.owner, "chinook", "SELECT 1", nil)
			for _, err := range []error{createErr, getErr, deleteErr, queryErr} {
				if !errors.Is(err, ErrRegisteredSandboxUserRequired) {
					t.Fatalf("got %v", err)
				}
			}
		})
	}
}

func TestWritableSandboxRegisteredOwnerPropagatesUnavailableProfileStore(t *testing.T) {
	want := errors.New("profile store offline")
	ctx := facade.NewContextWithUserID(facade.WithSneatDBProvider(context.Background(), func(context.Context) (dal.DB, error) { return nil, want }), "user-a")
	if err := requireRegisteredSandboxOwner(ctx, "user-a"); !errors.Is(err, want) {
		t.Fatalf("error=%v", err)
	}
}

func TestConfiguredWritableSandboxRejectsIncompleteHostConfiguration(t *testing.T) {
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	ctx := facade.WithSneatDB(context.Background(), db)
	valid := WritableSandboxConfig{Enabled: true, NeonAPIKey: "test-key", NeonProjectID: "project-test", NeonSourceBranchID: "branch-test", NeonAdminRole: "owner", NeonWriterPasswordKey: "01234567890123456789012345678901"}
	for _, tc := range []struct {
		name   string
		modify func(*WritableSandboxConfig)
	}{
		{"disabled", func(c *WritableSandboxConfig) { c.Enabled = false }},
		{"missing admin", func(c *WritableSandboxConfig) { c.NeonAdminRole = "" }},
		{"short writer key", func(c *WritableSandboxConfig) { c.NeonWriterPasswordKey = "short" }},
		{"missing API key", func(c *WritableSandboxConfig) { c.NeonAPIKey = "" }},
		{"missing source project", func(c *WritableSandboxConfig) { c.NeonProjectID = "" }},
		{"missing source branch", func(c *WritableSandboxConfig) { c.NeonSourceBranchID = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := valid
			tc.modify(&c)
			service, err := NewConfiguredWritableSandbox(ctx, c)
			if err == nil || service != nil {
				t.Fatalf("service=%v err=%v", service, err)
			}
		})
	}
	service, err := NewConfiguredWritableSandbox(ctx, valid)
	if err != nil || service == nil {
		t.Fatalf("valid host configuration: service=%v err=%v", service, err)
	}
	want := errors.New("unavailable DAL")
	_, err = NewConfiguredWritableSandbox(facade.WithSneatDBProvider(context.Background(), func(context.Context) (dal.DB, error) { return nil, want }), valid)
	if !errors.Is(err, want) {
		t.Fatalf("DAL failure=%v", err)
	}
}

func TestWritableSandboxInfoUsesSevenDayActivityExpiryAndCopiesDatabaseIDs(t *testing.T) {
	created := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	last := created.Add(24 * time.Hour)
	s := sandbox4ovdb.Sandbox{CreatedAt: created, LastActivityAt: last, SampleDatabaseBytes: 100, SampleGrowthLimitBytes: 110, BranchLogicalBytes: 0}
	info := sandboxInfo(s)
	if len(info.Databases) != 6 || !info.CreatedAt.Equal(created) || !info.LastActivityAt.Equal(last) || !info.IdleExpiresAt.Equal(last.Add(7*24*time.Hour)) || info.SampleDatabaseBytes != 100 || info.SampleGrowthLimitBytes != 110 || info.BranchLogicalBytes != 0 {
		t.Fatalf("info=%+v", info)
	}
	original := sandbox4ovdb.SampleDatabaseIDs[0]
	info.Databases[0] = "caller mutation"
	if sandbox4ovdb.SampleDatabaseIDs[0] != original {
		t.Fatal("response mutation changed shared sample IDs")
	}
}
