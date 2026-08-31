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
