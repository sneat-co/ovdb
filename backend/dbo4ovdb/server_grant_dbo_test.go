package dbo4ovdb

import (
	"testing"
	"time"
)

// validServerGrant returns a minimal valid ServerGrantDbo.
func validServerGrant() *ServerGrantDbo {
	g := &ServerGrantDbo{
		HostURL:    "http://127.0.0.1:6832",
		DatabaseID: "mydb",
		Status:     GrantStatusActive,
	}
	g.CreatedAt = time.Now()
	g.CreatedBy = "user1"
	return g
}

// TestServerGrantDbo_Validate_valid checks all three statuses pass validation.
func TestServerGrantDbo_Validate_valid(t *testing.T) {
	for _, status := range []string{GrantStatusActive, GrantStatusRevoked, GrantStatusBroken} {
		g := validServerGrant()
		g.Status = status
		if err := g.Validate(); err != nil {
			t.Errorf("expected valid grant with status=%s, got: %v", status, err)
		}
	}
}

// TestServerGrantDbo_Validate_invalid checks that invalid fields cause errors.
func TestServerGrantDbo_Validate_invalid(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*ServerGrantDbo)
	}{
		{"empty hostUrl", func(g *ServerGrantDbo) { g.HostURL = "" }},
		{"empty databaseId", func(g *ServerGrantDbo) { g.DatabaseID = "" }},
		{"empty status", func(g *ServerGrantDbo) { g.Status = "" }},
		{"unknown status", func(g *ServerGrantDbo) { g.Status = "banana" }},
		{"missing createdAt", func(g *ServerGrantDbo) { g.CreatedAt = time.Time{} }},
		{"missing createdBy", func(g *ServerGrantDbo) { g.CreatedBy = "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := validServerGrant()
			tt.mutate(g)
			if err := g.Validate(); err == nil {
				t.Errorf("expected validation error for %q, got nil", tt.name)
			}
		})
	}
}

// TestValidateOvdbHostURL covers valid and invalid host URL values.
func TestValidateOvdbHostURL(t *testing.T) {
	valid := []string{
		"http://127.0.0.1:6832",
		"http://localhost",
		"http://localhost:6832",
		"https://ovdb.example.com",
		"https://ovdb.example.com:8443",
		"http://127.0.0.1:6832/",       // trailing slash is allowed (callers trim it)
		"https://ovdb.example.com/api", // path is allowed
	}
	for _, u := range valid {
		if err := ValidateOvdbHostURL(u); err != nil {
			t.Errorf("expected %q to be valid, got: %v", u, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"http://[::1", // does not parse
		"ftp://example.com",
		"javascript:alert(1)",
		"//example.com",                // no scheme
		"example.com",                  // no scheme
		"http://",                      // empty host
		"http://user:pass@example.com", // embedded userinfo
		"http://example.com#frag",      // fragment
	}
	for _, u := range invalid {
		if err := ValidateOvdbHostURL(u); err == nil {
			t.Errorf("expected %q to be invalid, got nil error", u)
		}
	}
}

// TestValidateOvdbDatabaseID covers valid and invalid database IDs.
func TestValidateOvdbDatabaseID(t *testing.T) {
	valid := []string{
		"mydb",
		"a",
		"MyDB123",
		"my-db",
		"my_db",
		"abc123_def-456",
	}
	for _, id := range valid {
		if err := ValidateOvdbDatabaseID(id); err != nil {
			t.Errorf("expected %q to be valid, got: %v", id, err)
		}
	}

	invalid := []string{
		"",
		" ",
		"-mydb", // starts with hyphen
		"_mydb", // starts with underscore
		"my db", // space
		"my/db", // slash
		"my.db", // dot
	}
	for _, id := range invalid {
		if err := ValidateOvdbDatabaseID(id); err == nil {
			t.Errorf("expected %q to be invalid, got nil error", id)
		}
	}
}
