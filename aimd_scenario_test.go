package jorb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// simulateHiddenLimit makes calls to a pretend API that accepts limit calls per second and rejects the rest. The API has
// a token for each call it accepts now. It gets limit new ones per second and keeps at most a tenth of a second's worth,
// so it allows small bursts. The calls go out one after another at the limiter's rate, in the fake clock's time, so
// 10 minutes take no real time. It returns the rate after each second.
func simulateHiddenLimit(clk *fakeClock, lim *AIMDRateLimiter, limit float64, length time.Duration) (rates []float64) {
	start := clk.Now()
	tokens := limit / 10
	for {
		wait := 1 / lim.Current()
		clk.Add(time.Duration(wait * float64(time.Second)))
		tokens = min(max(limit/10, 1), tokens+wait*limit)
		for clk.Now().Sub(start) >= time.Duration(len(rates)+1)*time.Second {
			rates = append(rates, lim.Current())
			if len(rates) == int(length.Seconds()) {
				return rates
			}
		}
		if tokens < 1 {
			lim.Backoff()
		} else {
			tokens--
			lim.OnSuccess()
		}
	}
}

// Runs a limiter with the default settings against an API whose limit it doesn't know. It must find the limit in time,
// whether it starts too low or too high, and then stay just below it. With settings that are too careful it would take
// hours or leave a lot unused, and with ones that are too bold it would stay above the limit.
func TestAIMD_HiddenLimit(t *testing.T) {
	tests := []struct {
		name           string
		limit, initial float64
		findsIt        time.Duration // the rate must be between 80% and 110% of the limit from then on
	}{
		{"starts far below 10,000 per second", 10_000, 50, 5 * time.Minute},
		{"starts far above 10 per second", 10, 8_000, 30 * time.Second},
		{"starts below 100 per second", 100, 20, 90 * time.Second},
		{"starts above 10 per second", 10, 200, 20 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clk := newFakeClock()
			lim := NewAIMDRateLimiterWithConfig(AIMDRateLimiterConfig{Initial: tt.initial, Min: 1, Max: 20_000, Clock: clk})

			// Only look at the rates after the time it has to find the limit.
			rates := simulateHiddenLimit(clk, lim, tt.limit, 10*time.Minute)[int(tt.findsIt.Seconds()):]

			// The rate climbs until calls are rejected, so it goes a little over the limit, and a cut takes it to 85% of
			// that. The bounds leave some room around this.
			sum := 0.0
			for _, r := range rates {
				assert.GreaterOrEqual(t, r, 0.8*tt.limit)
				assert.LessOrEqual(t, r, 1.1*tt.limit)
				sum += r
			}
			assert.Greater(t, sum/float64(len(rates)), 0.9*tt.limit, "average rate")
		})
	}
}

// The limiter's part in a run is tested in processor_test.go (TestProcessor_AIMDBackoff and
// TestProcessor_AIMDWithMultipleJobs).
