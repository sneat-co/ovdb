package sandbox4ovdb

import "testing"

func TestValidateSandboxStatementChecksRequestBounds(t *testing.T) {
	for _, sql := range []string{
		"SELECT count(*) FROM public.artist",
		"INSERT INTO public.artist (name) VALUES ($1)",
		"UPDATE public.artist SET name = $1 WHERE artist_id = $2",
		"DELETE FROM public.artist WHERE artist_id = $1",
	} {
		if err := ValidateSandboxStatement(sql); err != nil {
			t.Errorf("rejected %q: %v", sql, err)
		}
	}
	if err := ValidateSandboxStatement("  "); err == nil {
		t.Fatal("accepted empty SQL")
	}
	if err := ValidateSandboxStatement(string(make([]byte, MaxQueryBodyBytes+1))); err == nil {
		t.Fatal("accepted oversized SQL")
	}
}

func TestClassifyExplainPlanRejectsNestedAndUnsupportedMutations(t *testing.T) {
	for _, tc := range []struct {
		name, plan string
		want       sandboxStatement
		wantErr    bool
	}{
		{"read", `[{"Plan":{"Node Type":"Seq Scan"}}]`, sandboxSelect, false},
		{"insert", `[{"Plan":{"Node Type":"ModifyTable","Operation":"Insert"}}]`, sandboxInsert, false},
		{"delete", `[{"Plan":{"Node Type":"ModifyTable","Operation":"Delete"}}]`, sandboxDelete, false},
		{"nested dml", `[{"Plan":{"Node Type":"CTE Scan","Plans":[{"Node Type":"ModifyTable","Operation":"Insert"}]}}]`, "", true},
		{"merge", `[{"Plan":{"Node Type":"ModifyTable","Operation":"Merge"}}]`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := classifyExplainPlan([]byte(tc.plan))
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("got (%q,%v), want (%q, err=%v)", got, err, tc.want, tc.wantErr)
			}
		})
	}
}
