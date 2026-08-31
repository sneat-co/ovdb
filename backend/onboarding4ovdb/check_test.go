package onboarding4ovdb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/go-github/v88/github"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
)

func TestObserveValidationCheckMapsExactCheckStates(t *testing.T) {
	for _, tc := range []struct {
		name, status, conclusion string
		merged                   bool
		wantState                connection4ovdb.OnboardingState
		wantConclusion           connection4ovdb.CheckConclusion
	}{
		{name: "pending", status: "queued", wantState: connection4ovdb.OnboardingValidating},
		{name: "failed", status: "completed", conclusion: "failure", wantState: connection4ovdb.OnboardingChecksFailed, wantConclusion: connection4ovdb.CheckFailure},
		{name: "ready", status: "completed", conclusion: "success", wantState: connection4ovdb.OnboardingReadyToMerge, wantConclusion: connection4ovdb.CheckSuccess},
		{name: "merged", status: "completed", conclusion: "success", merged: true, wantState: connection4ovdb.OnboardingReady, wantConclusion: connection4ovdb.CheckSuccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/o/r/commits/head/check-runs" || r.URL.Query().Get("check_name") != ValidationCheckName {
					t.Fatalf("unexpected check request: %s", r.URL.String())
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "check_runs": []any{map[string]any{"name": ValidationCheckName, "status": tc.status, "conclusion": tc.conclusion}}})
			}))
			defer srv.Close()
			base := srv.URL + "/"
			client, err := github.NewClient(github.WithURLs(&base, &base))
			if err != nil {
				t.Fatal(err)
			}
			gotConclusion, gotState, err := observeValidationCheck(context.Background(), client, "o", "r", "head", tc.merged)
			if err != nil || gotState != tc.wantState || gotConclusion != tc.wantConclusion {
				t.Fatalf("got conclusion=%q state=%q err=%v", gotConclusion, gotState, err)
			}
		})
	}
}
