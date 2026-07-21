package dbo4ovdb

import (
	"testing"
	"time"
)

func validUserOvdbSpaceCredentials() *UserOvdbSpaceCredentials {
	c := &UserOvdbSpaceCredentials{
		Token: "secret-token",
	}
	c.CreatedAt = time.Now()
	c.CreatedBy = "user1"
	return c
}

func TestUserOvdbSpaceCredentials_Validate_valid(t *testing.T) {
	// without optional HostURL
	if err := validUserOvdbSpaceCredentials().Validate(); err != nil {
		t.Errorf("expected valid credentials, got: %v", err)
	}
	// with valid optional HostURL
	c := validUserOvdbSpaceCredentials()
	c.HostURL = "http://127.0.0.1:6832"
	if err := c.Validate(); err != nil {
		t.Errorf("expected valid credentials with hostUrl, got: %v", err)
	}
}

func TestUserOvdbSpaceCredentials_Validate_invalid(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*UserOvdbSpaceCredentials)
	}{
		{"empty token", func(c *UserOvdbSpaceCredentials) { c.Token = "" }},
		{"invalid hostUrl", func(c *UserOvdbSpaceCredentials) { c.HostURL = "ftp://bad" }},
		{"userinfo in hostUrl", func(c *UserOvdbSpaceCredentials) { c.HostURL = "http://u:p@host" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validUserOvdbSpaceCredentials()
			tt.mutate(c)
			if err := c.Validate(); err == nil {
				t.Errorf("expected validation error for %q, got nil", tt.name)
			}
		})
	}
}

func TestUserOvdbDbo_Validate_empty(t *testing.T) {
	// Empty dbo (no credentials) is valid.
	if err := new(UserOvdbDbo).Validate(); err != nil {
		t.Errorf("expected empty UserOvdbDbo to be valid, got: %v", err)
	}
}

func TestUserOvdbDbo_Validate_valid(t *testing.T) {
	dbo := &UserOvdbDbo{
		Credentials: map[string]*UserOvdbSpaceCredentials{
			"space1": validUserOvdbSpaceCredentials(),
		},
	}
	if err := dbo.Validate(); err != nil {
		t.Errorf("expected valid UserOvdbDbo, got: %v", err)
	}
}

func TestUserOvdbDbo_Validate_invalid(t *testing.T) {
	tests := []struct {
		name string
		dbo  *UserOvdbDbo
	}{
		{
			"empty spaceID key",
			&UserOvdbDbo{
				Credentials: map[string]*UserOvdbSpaceCredentials{
					"": validUserOvdbSpaceCredentials(),
				},
			},
		},
		{
			"nil credentials entry",
			&UserOvdbDbo{
				Credentials: map[string]*UserOvdbSpaceCredentials{
					"space1": nil,
				},
			},
		},
		{
			"invalid credentials entry",
			&UserOvdbDbo{
				Credentials: map[string]*UserOvdbSpaceCredentials{
					"space1": {Token: ""}, // empty token
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.dbo.Validate(); err == nil {
				t.Errorf("expected validation error for %q, got nil", tt.name)
			}
		})
	}
}
