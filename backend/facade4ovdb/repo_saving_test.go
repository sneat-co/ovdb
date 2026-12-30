package facade4ovdb

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"testing"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/ovdb/backend/autosave4ovdb"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-go-core/sneatcoretesting"
)

type noopQueue struct{}

func (noopQueue) Enqueue(context.Context, autosave4ovdb.Task, time.Duration) error { return nil }

func TestNewRepoSavingAndConfiguration(t *testing.T) {
	mockSpaceMembershipResolver(t)
	t.Cleanup(func() { ConfigureRepoSaving(nil) })

	ConfigureRepoSaving(nil)
	if _, err := RepoSavingService(); !errors.Is(err, ErrRepoSavingNotConfigured) {
		t.Fatalf("expected ErrRepoSavingNotConfigured, got %v", err)
	}

	db := sneatcoretesting.NewInMemoryTestDB()
	getDB := func(context.Context) (dal.DB, error) { return db, nil }

	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	minter, err := token4ovdb.NewMinter("4209800", pemBytes)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := token4ovdb.NewInstallationVerifier("Iv1.test", "secret")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := NewRepoSaving(nil, minter, verifier, nil, noopQueue{}); err == nil {
		t.Error("accepted nil getDB")
	}
	if _, err := NewRepoSaving(getDB, nil, verifier, nil, noopQueue{}); err == nil {
		t.Error("accepted nil minter")
	}
	if _, err := NewRepoSaving(getDB, minter, nil, nil, noopQueue{}); err == nil {
		t.Error("accepted nil verifier")
	}
	if _, err := NewRepoSaving(getDB, minter, verifier, nil, nil); err == nil {
		t.Error("accepted nil queue")
	}

	t.Setenv(const4ovdb.EnvGitHubAppInstallURL, "https://github.com/apps/sneat-app/installations/new")
	rs, err := NewRepoSaving(getDB, minter, verifier, nil, noopQueue{})
	if err != nil {
		t.Fatalf("NewRepoSaving: %v", err)
	}
	if rs.Observer == nil || rs.Saver == nil || rs.RunTask == nil || rs.Service == nil {
		t.Fatalf("expected all components non-nil: %+v", rs)
	}

	ConfigureRepoSaving(rs)
	svc, err := RepoSavingService()
	if err != nil || svc != rs.Service {
		t.Fatalf("RepoSavingService = (%v, %v)", svc, err)
	}

	// Exercise configuredSpaceMembership bridge (admin + member).
	if st, err := svc.Status(context.Background(), adminUserID, string(testSpaceID)); err != nil || !st.CanManage {
		t.Fatalf("Status(admin) = (%+v, %v)", st, err)
	}
	if st, err := svc.Status(context.Background(), plainUserID, string(testSpaceID)); err != nil || st.CanManage {
		t.Fatalf("Status(member) = (%+v, %v)", st, err)
	}
	if err := rs.RunTask(context.Background(), autosave4ovdb.Task{SpaceID: string(testSpaceID)}); err != nil {
		t.Fatalf("RunTask on unconnected space = %v", err)
	}
	if err := rs.RunTask(context.Background(), autosave4ovdb.Task{Session: "missing-session"}); err != nil {
		t.Fatalf("RunTask on session cleanup = %v", err)
	}
}
