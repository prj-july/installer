package stick

import (
	"math"
	"testing"
)

func TestStepWeights(t *testing.T) {
	for _, m := range []Mode{Fresh, Update} {
		w := stepWeight(m)
		sum := 0.0
		for _, x := range w {
			sum += x
		}
		if len(w) != len(Steps) || math.Abs(sum-1) > 1e-9 {
			t.Errorf("%s: %d weights for %d steps, sum %v", m, len(w), len(Steps), sum)
		}
	}
	last := 0.0
	for n := 1; n < 100; n++ {
		f := eraseFraction(n)
		if f <= last || f >= 1 {
			t.Fatalf("eraseFraction(%d) = %v after %v", n, f, last)
		}
		last = f
	}
}
