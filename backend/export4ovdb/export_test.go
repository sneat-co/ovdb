package export4ovdb

import (
	"context"
	"errors"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"strings"
	"testing"
)

func TestSnapshotRevisionIsOrderIndependent(t *testing.T) {
	a := Snapshot{SchemaIdentity: SneatAppSpaceExportProfile, Files: []File{{Path: "sneat/spaces/s1/b", Content: []byte("b")}, {Path: "sneat/spaces/s1/a", Content: []byte("a")}}}
	b := Snapshot{SchemaIdentity: SneatAppSpaceExportProfile, Files: []File{{Path: "sneat/spaces/s1/a", Content: []byte("a")}, {Path: "sneat/spaces/s1/b", Content: []byte("b")}}}
	if DeterministicSourceRevision(a) != DeterministicSourceRevision(b) {
		t.Fatal("revision depends on file order")
	}
}
func TestSnapshotRejectsUnsafeAndDuplicatePaths(t *testing.T) {
	for _, s := range []Snapshot{{SchemaIdentity: "x", Files: []File{{Path: "sneat/spaces/../x"}}}, {SchemaIdentity: "x", Files: []File{{Path: "sneat/spaces/x/a"}, {Path: "sneat/spaces/x/a"}}}} {
		if err := s.Validate(); err == nil {
			t.Fatal("expected invalid snapshot")
		}
	}
}
func TestExportValidationAndHelpers(t *testing.T) {
	for _, r := range []Request{{}, {ApplicationID: "a", ConnectionID: "c", SpaceID: "s"}, {ApplicationID: "a", ConnectionID: "c", SpaceID: "../s", IdempotencyKey: "k"}} {
		if err := r.Validate(); err == nil {
			t.Fatal("expected request validation error")
		}
	}
	if contains([]string{"a"}, "b") {
		t.Fatal("unexpected membership")
	}
	if nowUTC(nil).IsZero() {
		t.Fatal("clock returned zero")
	}
}
func TestServiceRejectsConnectionNotReadyAndReaderFailure(t *testing.T) {
	base := &connection4ovdb.Connection{ID: "c", ApplicationID: "a", CreatedByUserID: "u", InstallationID: 1, RepositoryID: 1, Owner: "o", Name: "r", Branch: "main", SpaceIDs: []string{"s"}, Onboarding: connection4ovdb.Onboarding{State: connection4ovdb.OnboardingFailed}}
	svc := &Service{Connections: fakeConn{base}, Store: &fakeStore{}, Reader: fakeReader{Snapshot{SchemaIdentity: SneatAppSpaceExportProfile}}, Provider: fakeProvider{}}
	if _, err := svc.Start(context.Background(), Request{ApplicationID: "a", ConnectionID: "c", SpaceID: "s", IdempotencyKey: "k"}); err == nil {
		t.Fatal("expected not-ready error")
	}
}
func TestSafeBranchIsBoundedAndDistinct(t *testing.T) {
	a := safeBranch(strings.Repeat("x", 100), "a")
	b := safeBranch(strings.Repeat("x", 100), "b")
	if len(a) > 57 || a == b {
		t.Fatalf("branches a=%q b=%q", a, b)
	}
}

type fakeConn struct{ c *connection4ovdb.Connection }

func (f fakeConn) GetConnection(context.Context, string) (*connection4ovdb.Connection, error) {
	return f.c, nil
}

type fakeStore struct{ r *Receipt }

func (f *fakeStore) GetExport(context.Context, string) (*Receipt, error) {
	if f.r == nil {
		return nil, ErrExportNotFound
	}
	return f.r, nil
}
func (f *fakeStore) GetByIdempotency(context.Context, string, string, string, string) (*Receipt, error) {
	return f.GetExport(context.Background(), "")
}
func (f *fakeStore) CreateExport(_ context.Context, r *Receipt) error { f.r = r; return nil }
func (f *fakeStore) UpdateExport(_ context.Context, _ string, fn func(*Receipt) error) (*Receipt, error) {
	if f.r == nil {
		return nil, ErrExportNotFound
	}
	if err := fn(f.r); err != nil {
		return nil, err
	}
	return f.r, nil
}

type fakeReader struct{ s Snapshot }

func (f fakeReader) ReadCompleteSpaceSnapshot(context.Context, string) (Snapshot, error) {
	return f.s, nil
}

type errorReader struct{ err error }

func (r errorReader) ReadCompleteSpaceSnapshot(context.Context, string) (Snapshot, error) {
	return Snapshot{}, r.err
}

type errorLookupStore struct{ fakeStore }

func (s *errorLookupStore) GetByIdempotency(context.Context, string, string, string, string) (*Receipt, error) {
	return nil, errors.New("lookup failed")
}

type fakeProvider struct{}
type failingProvider struct{}
type disconnectedProvider struct{}

func (disconnectedProvider) CreateExport(context.Context, *connection4ovdb.Connection, Snapshot, string) (Receipt, error) {
	return Receipt{}, ErrExportDisconnected
}
func (disconnectedProvider) RefreshExport(context.Context, *Receipt) (Receipt, error) {
	return Receipt{}, ErrExportDisconnected
}

func (failingProvider) CreateExport(context.Context, *connection4ovdb.Connection, Snapshot, string) (Receipt, error) {
	return Receipt{}, errors.New("provider failed")
}
func (failingProvider) RefreshExport(context.Context, *Receipt) (Receipt, error) {
	return Receipt{}, errors.New("provider failed")
}

func (fakeProvider) CreateExport(context.Context, *connection4ovdb.Connection, Snapshot, string) (Receipt, error) {
	return Receipt{State: StateReadyToMerge}, nil
}
func (fakeProvider) RefreshExport(context.Context, *Receipt) (Receipt, error) {
	return Receipt{State: StateMerged}, nil
}

func TestServiceRejectsUnavailableAndInvalidStarts(t *testing.T) {
	base := &connection4ovdb.Connection{ID: "c", ApplicationID: "a", CreatedByUserID: "u", InstallationID: 1, RepositoryID: 1, Owner: "o", Name: "r", Branch: "main", SpaceIDs: []string{"s"}, Onboarding: connection4ovdb.Onboarding{State: connection4ovdb.OnboardingReady, ProfilePreexisting: true, DefaultHeadSHA: "x", CheckedHeadSHA: "x", CheckConclusion: connection4ovdb.CheckSuccess}}
	newService := func(reader SnapshotReader, provider Provider) *Service {
		return &Service{Connections: fakeConn{base}, Store: &fakeStore{}, Reader: reader, Provider: provider}
	}
	r := Request{ApplicationID: "a", ConnectionID: "c", SpaceID: "s", IdempotencyKey: "k"}
	if _, err := (&Service{}).Start(context.Background(), r); !errors.Is(err, ErrSnapshotReaderUnavailable) {
		t.Fatalf("missing wiring: %v", err)
	}
	if _, err := newService(nil, fakeProvider{}).Start(context.Background(), r); !errors.Is(err, ErrSnapshotReaderUnavailable) {
		t.Fatalf("missing reader: %v", err)
	}
	if _, err := newService(fakeReader{Snapshot{SchemaIdentity: SneatAppSpaceExportProfile, Files: []File{{Path: "other/x"}}}}, fakeProvider{}).Start(context.Background(), r); err == nil {
		t.Fatal("expected invalid snapshot")
	}
	if _, err := newService(fakeReader{Snapshot{SchemaIdentity: SneatAppSpaceExportProfile, Files: []File{{Path: "sneat/spaces/s/a"}}}}, nil).Start(context.Background(), r); !errors.Is(err, ErrSnapshotReaderUnavailable) {
		t.Fatalf("missing provider: %v", err)
	}
}

func TestServiceStartPropagatesReaderAndStoreFailures(t *testing.T) {
	base := &connection4ovdb.Connection{ID: "c", ApplicationID: "a", CreatedByUserID: "u", InstallationID: 1, RepositoryID: 1, Owner: "o", Name: "r", Branch: "main", SpaceIDs: []string{"s"}, Onboarding: connection4ovdb.Onboarding{State: connection4ovdb.OnboardingReady, ProfilePreexisting: true, DefaultHeadSHA: "x", CheckedHeadSHA: "x", CheckConclusion: connection4ovdb.CheckSuccess}}
	r := Request{ApplicationID: "a", ConnectionID: "c", SpaceID: "s", IdempotencyKey: "k"}
	readerErr := errors.New("reader unavailable")
	svc := &Service{Connections: fakeConn{base}, Store: &fakeStore{}, Reader: errorReader{readerErr}, Provider: fakeProvider{}}
	if _, err := svc.Start(context.Background(), r); !errors.Is(err, readerErr) {
		t.Fatalf("reader error: %v", err)
	}
	svc.Reader = fakeReader{Snapshot{SchemaIdentity: SneatAppSpaceExportProfile, Files: []File{{Path: "sneat/spaces/s/a"}}}}
	svc.Store = &errorLookupStore{}
	if _, err := svc.Start(context.Background(), r); err == nil || err.Error() != "lookup failed" {
		t.Fatalf("store lookup error: %v", err)
	}
}

func TestServiceRefreshColdLookupAndIdentityErrors(t *testing.T) {
	st := &fakeStore{r: &Receipt{ID: "id", ApplicationID: "a", ConnectionID: "c", SpaceID: "s", State: StateReadyToMerge}}
	svc := &Service{Store: st, Provider: fakeProvider{}}
	got, err := svc.Refresh(context.Background(), Request{ApplicationID: "a", ConnectionID: "c", SpaceID: "s"}, "")
	if err != nil || got.State != StateMerged {
		t.Fatalf("cold refresh: %+v %v", got, err)
	}
	if _, err = svc.Refresh(context.Background(), Request{ApplicationID: "other", ConnectionID: "c", SpaceID: "s"}, "id"); err == nil {
		t.Fatal("expected identity mismatch")
	}
}
func TestServiceRefreshProviderConflictPreservesFailureState(t *testing.T) {
	st := &fakeStore{r: &Receipt{ID: "a:c:s", ApplicationID: "a", ConnectionID: "c", SpaceID: "s", State: StateReadyToMerge}}
	svc := &Service{Store: st, Provider: conflictProvider{}}
	_, err := svc.Refresh(context.Background(), Request{ApplicationID: "a", ConnectionID: "c", SpaceID: "s"}, "")
	if !errors.Is(err, ErrExportConflict) || st.r.State != StateFailed {
		t.Fatalf("err=%v receipt=%+v", err, st.r)
	}
}

func TestServiceRefreshProviderDriftPersistsDisconnected(t *testing.T) {
	st := &fakeStore{r: &Receipt{ID: "a:c:s", ApplicationID: "a", ConnectionID: "c", SpaceID: "s", State: StateReadyToMerge}}
	svc := &Service{Store: st, Provider: disconnectedProvider{}}
	_, err := svc.Refresh(context.Background(), Request{ApplicationID: "a", ConnectionID: "c", SpaceID: "s"}, "")
	if !errors.Is(err, ErrExportDisconnected) || st.r.State != StateDisconnected {
		t.Fatalf("provider drift must persist disconnected: receipt=%+v err=%v", st.r, err)
	}
}

type conflictProvider struct{}

func (conflictProvider) CreateExport(context.Context, *connection4ovdb.Connection, Snapshot, string) (Receipt, error) {
	return Receipt{}, nil
}
func (conflictProvider) RefreshExport(context.Context, *Receipt) (Receipt, error) {
	return Receipt{}, ErrExportConflict
}
func TestServiceMarksReservationFailedWhenProviderFails(t *testing.T) {
	base := &connection4ovdb.Connection{ID: "c", ApplicationID: "a", CreatedByUserID: "u", InstallationID: 1, RepositoryID: 1, Owner: "o", Name: "r", Branch: "main", SpaceIDs: []string{"s"}, Onboarding: connection4ovdb.Onboarding{State: connection4ovdb.OnboardingReady, ProfilePreexisting: true, DefaultHeadSHA: "x", CheckedHeadSHA: "x", CheckConclusion: connection4ovdb.CheckSuccess}}
	st := &fakeStore{}
	svc := &Service{Connections: fakeConn{base}, Store: st, Reader: fakeReader{Snapshot{SchemaIdentity: SneatAppSpaceExportProfile, Files: []File{{Path: "sneat/spaces/s/a"}}}}, Provider: failingProvider{}}
	if _, err := svc.Start(context.Background(), Request{ApplicationID: "a", ConnectionID: "c", SpaceID: "s", IdempotencyKey: "k"}); err == nil || st.r.State != StateFailed {
		t.Fatalf("err=%v receipt=%+v", err, st.r)
	}
}

func TestServiceMarksDisconnectedReceiptOnProviderDrift(t *testing.T) {
	base := &connection4ovdb.Connection{ID: "c", ApplicationID: "a", CreatedByUserID: "u", InstallationID: 1, RepositoryID: 1, Owner: "o", Name: "r", Branch: "main", SpaceIDs: []string{"s"}, Onboarding: connection4ovdb.Onboarding{State: connection4ovdb.OnboardingReady, ProfilePreexisting: true, DefaultHeadSHA: "x", CheckedHeadSHA: "x", CheckConclusion: connection4ovdb.CheckSuccess}}
	st := &fakeStore{}
	svc := &Service{Connections: fakeConn{base}, Store: st, Reader: fakeReader{Snapshot{SchemaIdentity: SneatAppSpaceExportProfile, Files: []File{{Path: "sneat/spaces/s/a"}}}}, Provider: disconnectedProvider{}}
	if _, err := svc.Start(context.Background(), Request{ApplicationID: "a", ConnectionID: "c", SpaceID: "s", IdempotencyKey: "k"}); !errors.Is(err, ErrExportDisconnected) || st.r.State != StateDisconnected {
		t.Fatalf("provider drift must persist disconnected receipt: receipt=%+v err=%v", st.r, err)
	}
}
func TestServiceStartRequiresReadyConnectionAndReplays(t *testing.T) {
	base := &connection4ovdb.Connection{ID: "c", ApplicationID: "a", CreatedByUserID: "u", InstallationID: 1, RepositoryID: 1, Owner: "o", Name: "r", Branch: "main", SpaceIDs: []string{"s"}, Onboarding: connection4ovdb.Onboarding{State: connection4ovdb.OnboardingReady, ProfilePreexisting: true, DefaultHeadSHA: "x", CheckedHeadSHA: "x", CheckConclusion: connection4ovdb.CheckSuccess}}
	st := &fakeStore{}
	svc := &Service{Connections: fakeConn{base}, Store: st, Reader: fakeReader{Snapshot{SchemaIdentity: SneatAppSpaceExportProfile, Files: []File{{Path: "sneat/spaces/s/a"}}}}, Provider: fakeProvider{}}
	r := Request{ApplicationID: "a", ConnectionID: "c", SpaceID: "s", IdempotencyKey: "k"}
	one, err := svc.Start(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	two, err := svc.Start(context.Background(), r)
	if err != nil || two.ID != one.ID {
		t.Fatalf("replay: %v", err)
	}
	st.r.State = StateMerged
	if _, err = svc.Start(context.Background(), r); !errors.Is(err, ErrRepeatedExport) {
		t.Fatalf("expected terminal rejection, got %v", err)
	}
}
