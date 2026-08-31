package connection4ovdb

import "testing"

func validConnection() Connection {
	return Connection{
		ID: "conn-1", ApplicationID: "sneat.app", CreatedByUserID: "user-1", InstallationID: 11,
		RepositoryID: 22, Owner: "octo", Name: "vault", Branch: "main",
		SpaceIDs: []string{"space-1"}, Onboarding: Onboarding{State: OnboardingPending},
	}
}

func TestConnectionValidate(t *testing.T) {
	if err := validConnection().Validate(); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		mutate func(*Connection)
	}{
		{name: "id", mutate: func(c *Connection) { c.ID = "" }},
		{name: "application", mutate: func(c *Connection) { c.ApplicationID = "" }},
		{name: "creator", mutate: func(c *Connection) { c.CreatedByUserID = "" }},
		{name: "installation", mutate: func(c *Connection) { c.InstallationID = 0 }},
		{name: "owner", mutate: func(c *Connection) { c.Owner = "" }},
		{name: "name", mutate: func(c *Connection) { c.Name = "" }},
		{name: "branch", mutate: func(c *Connection) { c.Branch = "" }},
		{name: "Spaces", mutate: func(c *Connection) { c.SpaceIDs = nil }},
		{name: "onboarding", mutate: func(c *Connection) { c.Onboarding.State = "unknown" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			connection := validConnection()
			test.mutate(&connection)
			if err := connection.Validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestConnectionValidateRejectsMissingStableRepositoryID(t *testing.T) {
	c := validConnection()
	c.RepositoryID = 0
	if err := c.Validate(); err == nil {
		t.Fatal("expected repository ID validation error")
	}
}

func TestReadyToMergeOnboardingRequiresExactSuccessfulHead(t *testing.T) {
	c := validConnection()
	c.Onboarding = Onboarding{State: OnboardingReadyToMerge, PRHeadSHA: "new", CheckedHeadSHA: "old", CheckConclusion: CheckSuccess}
	if err := c.Validate(); err == nil {
		t.Fatal("expected exact-head validation error")
	}
	c.Onboarding.CheckedHeadSHA = c.Onboarding.PRHeadSHA
	c.Onboarding.CheckConclusion = CheckFailure
	if err := c.Validate(); err == nil {
		t.Fatal("expected unsuccessful check validation error")
	}
}

func TestReadyToMergeOnboardingAcceptsExactSuccessfulHead(t *testing.T) {
	c := validConnection()
	c.Onboarding = Onboarding{State: OnboardingReadyToMerge, PRHeadSHA: "new", CheckedHeadSHA: "new", CheckConclusion: CheckSuccess}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestReadyOnboardingRequiresMergedAndCheckedDefaultHead(t *testing.T) {
	c := validConnection()
	c.Onboarding = Onboarding{
		State: OnboardingReady, PRHeadSHA: "pr-head", MergeCommitSHA: "merge-head",
		DefaultHeadSHA: "default-head", CheckedHeadSHA: "default-head", CheckConclusion: CheckSuccess,
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Onboarding.CheckedHeadSHA = "stale-head"
	if err := c.Validate(); err == nil {
		t.Fatal("expected stale default-head check to fail validation")
	}
	c.Onboarding.CheckedHeadSHA = c.Onboarding.DefaultHeadSHA
	c.Onboarding.MergeCommitSHA = ""
	if err := c.Validate(); err == nil {
		t.Fatal("expected missing merge receipt to fail validation")
	}
	c.Onboarding.MergeCommitSHA = "merge-head"
	c.Onboarding.CheckConclusion = CheckFailure
	if err := c.Validate(); err == nil {
		t.Fatal("expected failed default-head check to fail validation")
	}
}

func TestReadyOnboardingAcceptsCheckedPreexistingProfile(t *testing.T) {
	c := validConnection()
	c.Onboarding = Onboarding{
		State: OnboardingReady, ProfilePreexisting: true,
		DefaultHeadSHA: "default-head", CheckedHeadSHA: "default-head", CheckConclusion: CheckSuccess,
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}
