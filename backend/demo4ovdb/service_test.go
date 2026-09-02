package demo4ovdb

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeStore struct {
	reserved Session
	replaced *Session
	ended    []string
}

func (s *fakeStore) Reserve(_ context.Context, session Session, limit int) (*Session, error) {
	if limit != 100 {
		return nil, errors.New("wrong capacity")
	}
	s.reserved = session
	return s.replaced, nil
}
func (s *fakeStore) Active(context.Context, string, string) (*Session, error) {
	return nil, ErrNotFound
}
func (s *fakeStore) End(_ context.Context, _ string, id string, at time.Time) (*Session, error) {
	s.ended = append(s.ended, id)
	return &Session{ID: id}, nil
}

type fakeSpaces struct{ calls int }

func (f *fakeSpaces) EnsureDemoSpace(context.Context, string, string) (string, error) {
	f.calls++
	return "space_1", nil
}

type fakeTunnels struct{ deleted []string }

func (f *fakeTunnels) Provision(context.Context, string) (string, string, string, error) {
	return "https://ovdb-demo-0123456789abcdef.demo.openvaultdb.com/", "origin", "tunnel", nil
}
func (f *fakeTunnels) Delete(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return nil
}

type fakeEdge struct {
	put     EdgeSession
	deleted []string
}

func (f *fakeEdge) Put(_ context.Context, _ string, session EdgeSession) error {
	f.put = session
	return nil
}
func (f *fakeEdge) Delete(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return nil
}

type fakeIDs struct{}

func (fakeIDs) NewSessionID() (string, error) { return "0123456789abcdef", nil }
func TestServiceCreatesBoundedSessionAndCompensatesReplacement(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{replaced: &Session{ID: "old_1"}}
	spaces := new(fakeSpaces)
	tunnels := new(fakeTunnels)
	edge := new(fakeEdge)
	service, err := NewService(Config{Store: store, Spaces: spaces, Tunnels: tunnels, Edge: edge, IDs: fakeIDs{}, Now: func() time.Time { return now }, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	session, err := service.Create(context.Background(), "user_1", "request_1")
	if err != nil {
		t.Fatal(err)
	}
	if session.SpaceID != "space_1" || !session.ExpiresAt.Equal(now.Add(time.Hour)) || edge.put.DatabaseID != DatabaseID || spaces.calls != 1 {
		t.Fatalf("session=%+v edge=%+v", session, edge.put)
	}
	if len(edge.deleted) != 1 || edge.deleted[0] != "old_1" || len(tunnels.deleted) != 1 {
		t.Fatalf("replacement cleanup edge=%v tunnel=%v", edge.deleted, tunnels.deleted)
	}
}
func TestServiceDisabledDoesNotCreateSpace(t *testing.T) {
	spaces := new(fakeSpaces)
	service, _ := NewService(Config{Store: &fakeStore{}, Spaces: spaces, Tunnels: &fakeTunnels{}, Edge: &fakeEdge{}, IDs: fakeIDs{}})
	if _, err := service.Create(context.Background(), "user_1", "request_1"); !errors.Is(err, ErrDisabled) || spaces.calls != 0 {
		t.Fatalf("err=%v calls=%d", err, spaces.calls)
	}
}
