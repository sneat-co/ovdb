package sandbox4ovdb

import "testing"

func TestDefaultPolicyDescribesGatewayBranchBounds(t *testing.T) {
	p := DefaultPolicy()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if p.IdleTTL.Hours() != 168 || p.GrowthPercent != 10 || p.MinComputeUnits != .25 || p.MaxComputeUnits != .25 || p.MaxSandboxes != 100 {
		t.Fatalf("unexpected branch policy: %+v", p)
	}
}

func TestPolicyRejectsComputeScalingAndInvalidLimits(t *testing.T) {
	for _, change := range []func(*Policy){func(p *Policy) { p.IdleTTL = 0 }, func(p *Policy) { p.GrowthPercent = 101 }, func(p *Policy) { p.MinComputeUnits = .5 }, func(p *Policy) { p.MaxComputeUnits = 1 }, func(p *Policy) { p.MaxSandboxes = 0 }} {
		p := DefaultPolicy()
		change(&p)
		if err := p.Validate(); err == nil {
			t.Fatalf("accepted policy %+v", p)
		}
	}
}
