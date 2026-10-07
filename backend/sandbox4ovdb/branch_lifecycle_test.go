package sandbox4ovdb

import (
	"math"
	"testing"
)

func TestGrowthLimitUsesCeilingAndRejectsOverflow(t *testing.T) {
	got, err := growthLimit(300_081_152, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got != 330_089_268 {
		t.Fatalf("growth limit=%d want 330089268", got)
	}
	got, err = growthLimit(1, 10)
	if err != nil || got != 2 {
		t.Fatalf("small growth limit=%d err=%v", got, err)
	}
	if _, err = growthLimit(math.MaxInt64, 10); err == nil {
		t.Fatal("accepted overflowing growth cap")
	}
}
