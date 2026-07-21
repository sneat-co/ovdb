package dal4ovdb

import (
	"testing"
)

func TestNewGitHubGrantKey(t *testing.T) {
	key := NewGitHubGrantKey("space1")
	// Expected Firestore path: /spaces/space1/ext/ovdb/grants/github
	if got := key.String(); got != "spaces/space1/ext/ovdb/grants/github" {
		t.Errorf("unexpected key path: %s", got)
	}
}

func TestNewGitHubGrantEntry(t *testing.T) {
	grant := NewGitHubGrantEntry("space1")
	if grant.ID != "github" {
		t.Errorf("expected ID 'github', got %q", grant.ID)
	}
	if grant.FullID != "space1:github" {
		t.Errorf("expected FullID 'space1:github', got %q", grant.FullID)
	}
	if grant.Data == nil {
		t.Error("expected non-nil Data")
	}
	if grant.Record == nil {
		t.Error("expected non-nil Record")
	}
	if grant.Key.Collection() != "grants" {
		t.Errorf("expected collection 'grants', got %q", grant.Key.Collection())
	}
}
