// Package sandbox4ovdb provisions one registered-user copy-on-write branch
// cloned from the shared read-only sample project. Neon applies compute size
// per branch; byte growth and idle expiry are enforced by this gateway.
package sandbox4ovdb

import (
	"errors"
	"time"
)

const (
	DefaultInactiveLifetime = 7 * 24 * time.Hour
	DefaultGrowthPercent    = 10
	DefaultMinComputeUnits  = 0.25
	DefaultMaxComputeUnits  = 0.25
	DefaultMaxSandboxes     = 100
	DefaultProvisionTimeout = 30 * time.Minute
)

var ErrInvalidPolicy = errors.New("invalid demo sandbox policy")

type Policy struct {
	IdleTTL          time.Duration
	GrowthPercent    int
	MinComputeUnits  float64
	MaxComputeUnits  float64
	MaxSandboxes     int
	ProvisionTimeout time.Duration
}

func DefaultPolicy() Policy {
	return Policy{IdleTTL: DefaultInactiveLifetime, GrowthPercent: DefaultGrowthPercent, MinComputeUnits: DefaultMinComputeUnits, MaxComputeUnits: DefaultMaxComputeUnits, MaxSandboxes: DefaultMaxSandboxes, ProvisionTimeout: DefaultProvisionTimeout}
}

func (p Policy) Validate() error {
	if p.IdleTTL <= 0 || p.GrowthPercent < 0 || p.GrowthPercent > 100 || p.MinComputeUnits != DefaultMinComputeUnits || p.MaxComputeUnits != DefaultMaxComputeUnits || p.MaxSandboxes < 1 || p.ProvisionTimeout <= 0 {
		return ErrInvalidPolicy
	}
	return nil
}
