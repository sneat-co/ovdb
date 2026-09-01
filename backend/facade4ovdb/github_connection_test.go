package facade4ovdb

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/onboarding4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/facade"
)

type fakeGitHubConnectionService struct {
	startRequest    onboarding4ovdb.StartRequest
	completeRequest onboarding4ovdb.CompleteRequest
	refreshRequest  onboarding4ovdb.RefreshRequest
	startResult     onboarding4ovdb.StartResult
	connection      *connection4ovdb.Connection
	err             error
}

type emptyUserContext struct{}

func (emptyUserContext) GetUserID() string { return "" }

func unauthenticatedContext() facade.ContextWithUser {
	return facade.NewContextWithUser(context.Background(), emptyUserContext{})
}

func (s *fakeGitHubConnectionService) Start(_ context.Context, request onboarding4ovdb.StartRequest) (onboarding4ovdb.StartResult, error) {
	s.startRequest = request
	return s.startResult, s.err
}

func (s *fakeGitHubConnectionService) Complete(_ context.Context, request onboarding4ovdb.CompleteRequest) (*connection4ovdb.Connection, error) {
	s.completeRequest = request
	return s.connection, s.err
}

func (s *fakeGitHubConnectionService) Refresh(_ context.Context, request onboarding4ovdb.RefreshRequest) (*connection4ovdb.Connection, error) {
	s.refreshRequest = request
	return s.connection, s.err
}

func mockGitHubService(t *testing.T, service githubConnectionService, serviceErr error) {
	t.Helper()
	original := newGitHubConnectionService
	t.Cleanup(func() { newGitHubConnectionService = original })
	newGitHubConnectionService = func(context.Context) (githubConnectionService, error) {
		return service, serviceErr
	}
}

func mockGitHubConnectionLookup(t *testing.T, connection *connection4ovdb.Connection, lookupErr error) {
	t.Helper()
	original := lookupGitHubConnectionForSpace
	t.Cleanup(func() { lookupGitHubConnectionForSpace = original })
	lookupGitHubConnectionForSpace = func(context.Context, string, string) (*connection4ovdb.Connection, error) {
		return connection, lookupErr
	}
}

func TestCompleteGitHubConnectionRequestValidate(t *testing.T) {
	if err := (CompleteGitHubConnectionRequest{State: "s", Code: "c"}).Validate(); err != nil {
		t.Fatalf("code-only callback rejected: %v", err)
	}
	valid := CompleteGitHubConnectionRequest{
		State: "session.nonce", Code: "oauth-code",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid request: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(*CompleteGitHubConnectionRequest)
	}{
		{name: "state", mutate: func(r *CompleteGitHubConnectionRequest) { r.State = "" }},
		{name: "code", mutate: func(r *CompleteGitHubConnectionRequest) { r.Code = " " }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := valid
			test.mutate(&request)
			if err := request.Validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestRefreshGitHubConnectionRequestValidate(t *testing.T) {
	if err := (RefreshGitHubConnectionRequest{}).Validate(); err == nil {
		t.Fatal("expected missing Space id to fail")
	}
	if err := (RefreshGitHubConnectionRequest{SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID}}).Validate(); err != nil {
		t.Fatalf("valid request: %v", err)
	}
}

func TestGitHubInstallURL(t *testing.T) {
	t.Setenv(const4ovdb.EnvGitHubAppInstallURL, "")
	if _, err := githubInstallURL("state"); err == nil {
		t.Fatal("expected missing environment error")
	}
	t.Setenv(const4ovdb.EnvGitHubAppInstallURL, "http://github.test/install")
	if _, err := githubInstallURL("state"); err == nil {
		t.Fatal("expected non-HTTPS URL error")
	}
	t.Setenv(const4ovdb.EnvGitHubAppInstallURL, "https://github.test/install?target=new&state=old")
	raw, err := githubInstallURL("new-state")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Query().Get("target") != "new" || parsed.Query().Get("state") != "new-state" {
		t.Fatalf("unexpected install URL: %s", raw)
	}
}

func TestStartGitHubConnection(t *testing.T) {
	request := dto4spaceus.SpaceRequest{SpaceID: testSpaceID}
	if _, err := StartGitHubConnection(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{}); err == nil {
		t.Fatal("expected invalid request error")
	}
	if _, err := StartGitHubConnection(unauthenticatedContext(), request); !errors.Is(err, facade.ErrUnauthorized) {
		t.Fatalf("expected unauthenticated error, got %v", err)
	}
	t.Run("success", func(t *testing.T) {
		mockWorkers(t, new(fakeTx))
		expiresAt := time.Date(2026, 8, 31, 12, 10, 0, 0, time.UTC)
		service := &fakeGitHubConnectionService{startResult: onboarding4ovdb.StartResult{State: "session.nonce", ExpiresAt: expiresAt}}
		mockGitHubService(t, service, nil)
		t.Setenv(const4ovdb.EnvGitHubAppInstallURL, "https://github.test/install")
		response, err := StartGitHubConnection(ctxWithUser(adminUserID), request)
		if err != nil {
			t.Fatal(err)
		}
		if service.startRequest.ApplicationID != SneatAppApplicationID || service.startRequest.UserID != adminUserID || service.startRequest.SpaceID != string(testSpaceID) {
			t.Fatalf("unexpected service request: %+v", service.startRequest)
		}
		if response.State != "session.nonce" || !response.ExpiresAt.Equal(expiresAt) || response.AuthorizationURL != "https://github.test/install?state=session.nonce" {
			t.Fatalf("unexpected response: %+v", response)
		}
	})
	t.Run("service construction error", func(t *testing.T) {
		mockWorkers(t, new(fakeTx))
		mockGitHubService(t, nil, errors.New("not configured"))
		if _, err := StartGitHubConnection(ctxWithUser(adminUserID), request); err == nil {
			t.Fatal("expected service error")
		}
	})
	t.Run("service start error", func(t *testing.T) {
		mockWorkers(t, new(fakeTx))
		mockGitHubService(t, &fakeGitHubConnectionService{err: errors.New("session unavailable")}, nil)
		if _, err := StartGitHubConnection(ctxWithUser(adminUserID), request); err == nil {
			t.Fatal("expected service start error")
		}
	})
	t.Run("install URL error", func(t *testing.T) {
		mockWorkers(t, new(fakeTx))
		mockGitHubService(t, &fakeGitHubConnectionService{startResult: onboarding4ovdb.StartResult{State: "session.nonce"}}, nil)
		t.Setenv(const4ovdb.EnvGitHubAppInstallURL, "")
		if _, err := StartGitHubConnection(ctxWithUser(adminUserID), request); err == nil {
			t.Fatal("expected install URL configuration error")
		}
	})
	t.Run("non-admin", func(t *testing.T) {
		mockWorkers(t, new(fakeTx))
		mockGitHubService(t, new(fakeGitHubConnectionService), nil)
		if _, err := StartGitHubConnection(ctxWithUser(plainUserID), request); !errors.Is(err, facade.ErrUnauthorized) {
			t.Fatalf("expected non-admin rejection, got %v", err)
		}
	})
}

func TestCompleteGitHubConnection(t *testing.T) {
	request := CompleteGitHubConnectionRequest{
		State: "session.nonce", Code: "oauth-code",
	}
	if _, err := CompleteGitHubConnection(ctxWithUser(adminUserID), CompleteGitHubConnectionRequest{}); err == nil {
		t.Fatal("expected invalid request error")
	}
	if _, err := CompleteGitHubConnection(unauthenticatedContext(), request); !errors.Is(err, facade.ErrUnauthorized) {
		t.Fatalf("expected unauthenticated error, got %v", err)
	}
	connection := &connection4ovdb.Connection{ID: "connection-1"}
	service := &fakeGitHubConnectionService{connection: connection}
	mockGitHubService(t, service, nil)
	response, err := CompleteGitHubConnection(ctxWithUser(adminUserID), request)
	if err != nil {
		t.Fatal(err)
	}
	if response.Connection != connection {
		t.Fatal("connection response was not returned")
	}
	got := service.completeRequest
	if got.ApplicationID != SneatAppApplicationID || got.UserID != adminUserID || got.State != request.State || got.OAuthCode != request.Code {
		t.Fatalf("unexpected service request: %+v", got)
	}
	t.Run("service construction error", func(t *testing.T) {
		mockGitHubService(t, nil, errors.New("not configured"))
		if _, err := CompleteGitHubConnection(ctxWithUser(adminUserID), request); err == nil {
			t.Fatal("expected service construction error")
		}
	})
	t.Run("service completion error", func(t *testing.T) {
		mockGitHubService(t, &fakeGitHubConnectionService{err: errors.New("callback rejected")}, nil)
		if response, err := CompleteGitHubConnection(ctxWithUser(adminUserID), request); err == nil || response.Connection != nil {
			t.Fatalf("expected service completion error, got response=%+v err=%v", response, err)
		}
	})
}

func TestRefreshGitHubConnection(t *testing.T) {
	request := RefreshGitHubConnectionRequest{
		SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID}, ConnectionID: "connection-1",
	}
	if _, err := RefreshGitHubConnection(ctxWithUser(adminUserID), RefreshGitHubConnectionRequest{}); err == nil {
		t.Fatal("expected invalid request error")
	}
	if _, err := RefreshGitHubConnection(unauthenticatedContext(), request); !errors.Is(err, facade.ErrUnauthorized) {
		t.Fatalf("expected unauthenticated error, got %v", err)
	}
	mockWorkers(t, new(fakeTx))
	connection := &connection4ovdb.Connection{ID: request.ConnectionID}
	service := &fakeGitHubConnectionService{connection: connection}
	mockGitHubService(t, service, nil)
	response, err := RefreshGitHubConnection(ctxWithUser(adminUserID), request)
	if err != nil {
		t.Fatal(err)
	}
	if response.Connection != connection {
		t.Fatal("connection response was not returned")
	}
	got := service.refreshRequest
	if got.ApplicationID != SneatAppApplicationID || got.SpaceID != string(testSpaceID) || got.ConnectionID != request.ConnectionID {
		t.Fatalf("unexpected service request: %+v", got)
	}
	t.Run("not connected yet", func(t *testing.T) {
		mockWorkers(t, new(fakeTx))
		mockGitHubConnectionLookup(t, nil, connection4ovdb.ErrConnectionNotFound)
		mockGitHubService(t, nil, errors.New("provider must not be constructed"))
		response, err := RefreshGitHubConnection(ctxWithUser(adminUserID), RefreshGitHubConnectionRequest{
			SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		})
		if err != nil || response.Connection != nil {
			t.Fatalf("expected an empty successful response, got response=%+v err=%v", response, err)
		}
	})
	t.Run("connection lookup", func(t *testing.T) {
		mockWorkers(t, new(fakeTx))
		found := &connection4ovdb.Connection{ID: "connection-from-space"}
		mockGitHubConnectionLookup(t, found, nil)
		service := &fakeGitHubConnectionService{connection: found}
		mockGitHubService(t, service, nil)
		response, err := RefreshGitHubConnection(ctxWithUser(adminUserID), RefreshGitHubConnectionRequest{
			SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		})
		if err != nil || response.Connection != found {
			t.Fatalf("expected the mapped connection, got response=%+v err=%v", response, err)
		}
		if service.refreshRequest.ConnectionID != found.ID {
			t.Fatalf("expected mapped connection id %q, got %+v", found.ID, service.refreshRequest)
		}
	})
	t.Run("connection lookup error", func(t *testing.T) {
		mockWorkers(t, new(fakeTx))
		mockGitHubConnectionLookup(t, nil, errors.New("database unavailable"))
		mockGitHubService(t, nil, errors.New("provider must not be constructed"))
		response, err := RefreshGitHubConnection(ctxWithUser(adminUserID), RefreshGitHubConnectionRequest{
			SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		})
		if err == nil || response.Connection != nil || !strings.Contains(err.Error(), "database unavailable") {
			t.Fatalf("expected the lookup error, got response=%+v err=%v", response, err)
		}
	})
	t.Run("explicit missing connection", func(t *testing.T) {
		mockWorkers(t, new(fakeTx))
		mockGitHubService(t, &fakeGitHubConnectionService{err: connection4ovdb.ErrConnectionNotFound}, nil)
		response, err := RefreshGitHubConnection(ctxWithUser(adminUserID), request)
		if !errors.Is(err, connection4ovdb.ErrConnectionNotFound) || response.Connection != nil {
			t.Fatalf("expected an explicit missing connection error, got response=%+v err=%v", response, err)
		}
	})
	t.Run("non-admin", func(t *testing.T) {
		mockWorkers(t, new(fakeTx))
		mockGitHubService(t, new(fakeGitHubConnectionService), nil)
		if _, err := RefreshGitHubConnection(ctxWithUser(plainUserID), request); !errors.Is(err, facade.ErrUnauthorized) {
			t.Fatalf("expected non-admin rejection, got %v", err)
		}
	})
	t.Run("service construction error", func(t *testing.T) {
		mockWorkers(t, new(fakeTx))
		mockGitHubService(t, nil, errors.New("not configured"))
		if _, err := RefreshGitHubConnection(ctxWithUser(adminUserID), request); err == nil {
			t.Fatal("expected service construction error")
		}
	})
	t.Run("service refresh error", func(t *testing.T) {
		mockWorkers(t, new(fakeTx))
		mockGitHubService(t, &fakeGitHubConnectionService{err: errors.New("checks unavailable")}, nil)
		if response, err := RefreshGitHubConnection(ctxWithUser(adminUserID), request); err == nil || response.Connection != nil {
			t.Fatalf("expected service refresh error, got response=%+v err=%v", response, err)
		}
	})
}
