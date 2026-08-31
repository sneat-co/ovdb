package connection4ovdb

import "testing"

func validConnection() Connection {
	return Connection{
		ID: "conn-1", ApplicationID: "sneat.app", InstallationID: 11,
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

func TestReadyOnboardingRequiresExactSuccessfulHead(t *testing.T) {
	c := validConnection()
	c.Onboarding = Onboarding{State: OnboardingReady, PRHeadSHA: "new", CheckedHeadSHA: "old", CheckConclusion: CheckSuccess}
	if err := c.Validate(); err == nil {
		t.Fatal("expected exact-head validation error")
	}
}

func TestReadyOnboardingAcceptsExactSuccessfulHead(t *testing.T) {
	c := validConnection()
	c.Onboarding = Onboarding{State: OnboardingReady, PRHeadSHA: "new", CheckedHeadSHA: "new", CheckConclusion: CheckSuccess}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}
