package dbo4ovdb

import (
	"strings"
	"testing"
	"time"
)

func validGrant() *GitHubGrantDbo {
	grant := &GitHubGrantDbo{
		InstallationID: 12345,
		Repo:           "owner/repo",
		Branch:         "main",
		Status:         GitHubGrantStatusActive,
	}
	grant.CreatedAt = time.Now()
	grant.CreatedBy = "user1"
	return grant
}

func TestGitHubGrantDbo_Validate_valid(t *testing.T) {
	for _, status := range []string{GitHubGrantStatusActive, GitHubGrantStatusRevoked, GitHubGrantStatusBroken} {
		grant := validGrant()
		grant.Status = status
		if err := grant.Validate(); err != nil {
			t.Errorf("expected valid grant with status=%s, got: %v", status, err)
		}
	}
	// Old grants without repositoryID stay valid, and grants with auto-save metadata are valid.
	withAutoSave := validGrant()
	withAutoSave.AutoSave = true
	withAutoSave.RepositoryID = 42
	withAutoSave.OwnerID = 1001
	withAutoSave.LastSavedAt = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	withAutoSave.LastCommit = "abc123"
	if err := withAutoSave.Validate(); err != nil {
		t.Errorf("expected valid auto-save grant, got: %v", err)
	}
}

func TestGitHubGrantDbo_Validate_invalid(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(grant *GitHubGrantDbo)
	}{
		{"zero installationID", func(g *GitHubGrantDbo) { g.InstallationID = 0 }},
		{"negative installationID", func(g *GitHubGrantDbo) { g.InstallationID = -1 }},
		{"empty repo", func(g *GitHubGrantDbo) { g.Repo = "" }},
		{"repo without owner", func(g *GitHubGrantDbo) { g.Repo = "/repo" }},
		{"repo without name", func(g *GitHubGrantDbo) { g.Repo = "owner/" }},
		{"repo without slash", func(g *GitHubGrantDbo) { g.Repo = "ownerrepo" }},
		{"repo with extra path", func(g *GitHubGrantDbo) { g.Repo = "owner/repo/extra" }},
		{"repo with spaces", func(g *GitHubGrantDbo) { g.Repo = "owner/re po" }},
		{"empty branch", func(g *GitHubGrantDbo) { g.Branch = "" }},
		{"empty status", func(g *GitHubGrantDbo) { g.Status = "" }},
		{"unknown status", func(g *GitHubGrantDbo) { g.Status = "banana" }},
		{"missing createdAt", func(g *GitHubGrantDbo) { g.CreatedAt = time.Time{} }},
		{"missing createdBy", func(g *GitHubGrantDbo) { g.CreatedBy = "" }},
		{"negative repositoryID", func(g *GitHubGrantDbo) { g.RepositoryID = -1 }},
		{"negative ownerID", func(g *GitHubGrantDbo) { g.OwnerID = -1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			grant := validGrant()
			tt.mutate(grant)
			if err := grant.Validate(); err == nil {
				t.Errorf("expected validation error for %q, got nil", tt.name)
			}
		})
	}
}

func TestValidateRepo(t *testing.T) {
	valid := []string{"owner/repo", "sneat-co/sneat-go", "a/b", "user1/my.repo_name-2"}
	for _, repo := range valid {
		if err := ValidateRepo(repo); err != nil {
			t.Errorf("expected %q to be valid, got: %v", repo, err)
		}
	}
	invalid := []string{"", " ", "owner", "owner/", "/repo", "owner/repo/extra", "-owner/repo", "owner/repo name"}
	for _, repo := range invalid {
		if err := ValidateRepo(repo); err == nil {
			t.Errorf("expected %q to be invalid, got nil error", repo)
		}
	}
}

func TestSplitRepo(t *testing.T) {
	owner, name := SplitRepo("sneat-co/sneat-go")
	if owner != "sneat-co" || name != "sneat-go" {
		t.Errorf("SplitRepo() = %q, %q", owner, name)
	}
	owner, name = SplitRepo("nopslash")
	if owner != "nopslash" || name != "" {
		t.Errorf("SplitRepo() = %q, %q", owner, name)
	}
}

func TestOvdbSpaceDbo_Validate(t *testing.T) {
	if err := new(OvdbSpaceDbo).Validate(); err != nil {
		t.Errorf("expected nil, got: %v", err)
	}
}

func TestValidateRepo_errorMentionsField(t *testing.T) {
	err := ValidateRepo("bad repo")
	if err == nil || !strings.Contains(err.Error(), "repo") {
		t.Errorf("expected error mentioning 'repo', got: %v", err)
	}
}
