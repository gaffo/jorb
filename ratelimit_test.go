package jorb

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// fakeClock is a deterministic clock for tests. Advance with Add between steps.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Unix(1_700_000_000, 0)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// testAIMD returns a limiter with a fake clock whose steps are easy to follow: every Backoff halves the rate, and it goes
// up by 10% at most once per millisecond. Call tickBetweenIncreases between two OnSuccess calls that should both count.
func testAIMD(t testing.TB, clk *fakeClock, initial, min, max float64) *AIMDRateLimiter {
	t.Helper()
	return NewAIMDRateLimiterWithConfig(AIMDRateLimiterConfig{
		Initial:             initial,
		Min:                 min,
		Max:                 max,
		Clock:               clk,
		IncreaseFactor:      1.1,
		IncreaseInterval:    time.Millisecond,
		BackoffFactor:       0.5,
		DisableBackoffMerge: true,
	})
}

func tickBetweenIncreases(clk *fakeClock) {
	clk.Add(time.Millisecond)
}

func TestRateLimitError(t *testing.T) {
	baseErr := errors.New("too many requests")
	rle := &RateLimitError{Err: baseErr}

	if rle.Error() != "rate limit exceeded: too many requests" {
		t.Errorf("Expected error message to contain base error, got: %s", rle.Error())
	}

	if !errors.Is(rle, baseErr) {
		t.Error("Expected RateLimitError to unwrap to base error")
	}

	if !IsRateLimitError(rle) {
		t.Error("Expected IsRateLimitError to return true for RateLimitError")
	}

	if IsRateLimitError(baseErr) {
		t.Error("Expected IsRateLimitError to return false for non-RateLimitError")
	}
}

func TestAIMDRateLimiter_Backoff(t *testing.T) {
	clk := newFakeClock()
	limiter := testAIMD(t, clk, 100, 10, 200)

	if limiter.Current() != 100 {
		t.Errorf("Expected initial rate of 100, got %f", limiter.Current())
	}

	limiter.Backoff()
	if limiter.Current() != 50 {
		t.Errorf("Expected rate of 50 after backoff, got %f", limiter.Current())
	}

	limiter.Backoff()
	if limiter.Current() != 25 {
		t.Errorf("Expected rate of 25 after second backoff, got %f", limiter.Current())
	}

	limiter.Backoff()
	if limiter.Current() != 12.5 {
		t.Errorf("Expected rate of 12.5 after third backoff, got %f", limiter.Current())
	}

	limiter.Backoff()
	if limiter.Current() != 10 {
		t.Errorf("Expected rate to be clamped at min of 10, got %f", limiter.Current())
	}
}

// Raises the rate again and again, and checks that it stops at the maximum. Without that it would climb for ever against
// an API that never rejects anything.
func TestAIMDRateLimiter_OnSuccess(t *testing.T) {
	clk := newFakeClock()
	limiter := testAIMD(t, clk, 100, 10, 200)

	// 8 increases of 10% are enough to get from 100 to 200.
	for i := 0; i < 100; i++ {
		tickBetweenIncreases(clk)
		limiter.OnSuccess()
	}

	if limiter.Current() != 200 {
		t.Errorf("Expected rate to be clamped at max of 200, got %f", limiter.Current())
	}

	limiter.OnSuccess()
	if limiter.Current() != 200 {
		t.Errorf("Expected rate to stay at max of 200, got %f", limiter.Current())
	}
}

// Raises the rate, cuts it and raises it again, as when the limiter goes up and down around an API's limit. Each step must
// start from the rate at that moment, or the limiter would lose what it found out.
func TestAIMDRateLimiter_SawtoothPattern(t *testing.T) {
	clk := newFakeClock()
	limiter := testAIMD(t, clk, 100, 10, 200)
	raiseTwice := func() {
		for i := 0; i < 2; i++ {
			tickBetweenIncreases(clk)
			limiter.OnSuccess()
		}
	}

	// The 1e-9 only allows for rounding.
	raiseTwice()
	assert.InDelta(t, 121, limiter.Current(), 1e-9, "100 and twice 10% more")
	limiter.Backoff()
	assert.InDelta(t, 60.5, limiter.Current(), 1e-9, "half of 121")
	raiseTwice()
	assert.InDelta(t, 73.205, limiter.Current(), 1e-9, "60.5 and twice 10% more")
}

func TestAIMDRateLimiter_ImplementsBackoffRateLimiter(t *testing.T) {
	var _ BackoffRateLimiter = &AIMDRateLimiter{}
}

// Cuts the rate many times after it went up and down, and checks that it stops at the minimum. Otherwise an outage of the
// API would take the rate so low that the run hardly moves afterwards.
func TestAIMDRateLimiter_Integration(t *testing.T) {
	clk := newFakeClock()
	limiter := testAIMD(t, clk, 100, 10, 200)

	tickBetweenIncreases(clk)
	limiter.OnSuccess()
	assert.InDelta(t, 110, limiter.Current(), 1e-9, "10% more, and 1e-9 for rounding")
	limiter.Backoff()
	assert.InDelta(t, 55, limiter.Current(), 1e-9, "half of 110")

	// 3 cuts would be enough to get from 55 to below 10.
	for i := 0; i < 10; i++ {
		limiter.Backoff()
	}
	if limiter.Current() != 10 {
		t.Errorf("Expected rate to be at minimum of 10, got %f", limiter.Current())
	}
}

func TestAIMDRateLimiter_Concurrency(t *testing.T) {
	clk := newFakeClock()
	limiter := testAIMD(t, clk, 100, 10, 200)
	done := make(chan bool)

	for i := 0; i < 10; i++ {
		go func() {
			limiter.Backoff()
			done <- true
		}()
	}

	for i := 0; i < 10; i++ {
		go func() {
			limiter.OnSuccess()
			done <- true
		}()
	}

	for i := 0; i < 20; i++ {
		<-done
	}

	// Advance clock so a single OnSuccess can apply if below max
	clk.Add(time.Millisecond)

	current := limiter.Current()
	if current < 10 || current > 200 {
		t.Errorf("Expected rate to be within bounds [10, 200], got %f", current)
	}
}

// Reports 50 successes at the same moment, as when many calls finish together. They must raise the rate only once per
// IncreaseInterval, or it would climb faster the more jobs there are.
func TestAIMDRateLimiter_DefaultIncreaseDebouncing(t *testing.T) {
	clk := newFakeClock()
	limiter := NewAIMDRateLimiterWithConfig(AIMDRateLimiterConfig{
		Initial:             100,
		Min:                 10,
		Max:                 200,
		Clock:               clk,
		IncreaseInterval:    500 * time.Millisecond,
		DisableBackoffMerge: true,
	})

	for i := 0; i < 50; i++ {
		limiter.OnSuccess()
	}
	assert.InDelta(t, 102, limiter.Current(), 1e-9, "one increase of 2%, and 1e-9 for rounding")

	// 600ms is more than the interval of 500ms. The 50 successes are enough to show that the rate is used.
	clk.Add(600 * time.Millisecond)
	limiter.OnSuccess()
	assert.InDelta(t, 104.04, limiter.Current(), 1e-9, "another 2%")
}

// Reports 20 rejections at the same moment, as when many jobs hit the limit together. They must lower the rate only
// once, or it would end up far below the limit.
func TestAIMDRateLimiter_DefaultBackoffCoalescing(t *testing.T) {
	clk := newFakeClock()
	limiter := NewAIMDRateLimiterWithConfig(AIMDRateLimiterConfig{
		Initial: 100,
		Min:     10,
		Max:     200,
		Clock:   clk,
	})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			limiter.Backoff()
		}()
	}
	wg.Wait()
	if got := limiter.Current(); got != 85 {
		t.Errorf("Expected single effective backoff in debounce window (85), got %f", got)
	}
}

// Checks how far the rate goes up and down with each combination of settings, and that it doesn't go up again too early.
// Without this, a setting could be ignored, or change something that its name doesn't say.
func TestAIMDRateLimiter_Settings(t *testing.T) {
	tests := []struct {
		name     string
		cfg      AIMDRateLimiterConfig
		up1, up2 float64 // rate after one and two increases from 100
		down     float64 // rate after a Backoff at 100
		interval time.Duration
	}{
		{"defaults", AIMDRateLimiterConfig{}, 102, 104.04, 85, time.Second},
		{"all three", AIMDRateLimiterConfig{IncreaseFactor: 1.5, IncreaseInterval: 2 * time.Second, BackoffFactor: 0.25}, 150, 225, 25, 2 * time.Second},
		{"only IncreaseFactor", AIMDRateLimiterConfig{IncreaseFactor: 1.5}, 150, 225, 85, time.Second},
		{"only IncreaseInterval", AIMDRateLimiterConfig{IncreaseInterval: 2 * time.Second}, 102, 104.04, 85, 2 * time.Second},
		{"only BackoffFactor", AIMDRateLimiterConfig{BackoffFactor: 0.5}, 102, 104.04, 50, time.Second},
		// Someone may write 0.02 for 2% more, or 15 for 15% less. Used as they are, a success would raise the rate by
		// only 0.5, and a rejection would speed it up.
		{"factors that can't work", AIMDRateLimiterConfig{IncreaseFactor: 0.02, BackoffFactor: 15}, 102, 104.04, 85, time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clk := newFakeClock()
			tt.cfg.Initial, tt.cfg.Min, tt.cfg.Max, tt.cfg.Clock = 100, 1, 1000, clk

			// The first success raises the rate at once. The 1e-9 here and below only allows for rounding.
			limiter := NewAIMDRateLimiterWithConfig(tt.cfg)
			limiter.OnSuccess()
			assert.InDelta(t, tt.up1, limiter.Current(), 1e-9)

			// The next increase has to wait for the interval, however many calls succeed. 500 are also enough to show that
			// the rate is used, which it has to be to go up.
			for range 500 {
				limiter.OnSuccess()
			}
			clk.Add(tt.interval - 1) // one nanosecond too early
			limiter.OnSuccess()
			assert.InDelta(t, tt.up1, limiter.Current(), 1e-9, "went up too early")
			clk.Add(1)
			limiter.OnSuccess()
			assert.InDelta(t, tt.up2, limiter.Current(), 1e-9)

			// A new limiter, so that the rate is 100 again.
			limiter = NewAIMDRateLimiterWithConfig(tt.cfg)
			limiter.Backoff()
			assert.InDelta(t, tt.down, limiter.Current(), 1e-9)

			// The next success raises it at once, even right after an increase, so that it doesn't stay low for no reason.
			limiter = NewAIMDRateLimiterWithConfig(tt.cfg)
			limiter.OnSuccess()
			limiter.Backoff()
			low := limiter.Current()
			limiter.OnSuccess()
			assert.Greater(t, limiter.Current(), low)
		})
	}
}

// Raises a rate of 1 call per second. 2% of that is so little that it would take almost 2 minutes to get to 10.
func TestAIMDRateLimiter_GoesUpByAtLeastHalfACall(t *testing.T) {
	limiter := NewAIMDRateLimiter(1, 1, 1000)
	limiter.OnSuccess()
	assert.Equal(t, 1.5, limiter.Current())
}

// Makes fewer calls than the rate allows, and then more. With few jobs, successes say nothing about how many calls the
// API allows. If the rate went up anyway it would get to the maximum, and the next rush of jobs would hit the limit hard.
func TestAIMDRateLimiter_StaysWhileNotUsed(t *testing.T) {
	clk := newFakeClock()
	limiter := NewAIMDRateLimiterWithConfig(AIMDRateLimiterConfig{Initial: 100, Min: 1, Max: 1000, Clock: clk})
	limiter.OnSuccess() // the first one always raises the rate, here to 102
	perSecond := func(calls int) {
		for range calls {
			clk.Add(time.Second / time.Duration(calls))
			limiter.OnSuccess()
		}
	}

	// 10 minutes would be enough to get to the maximum of 1000.
	for range 600 {
		perSecond(40)
	}
	assert.Equal(t, 102.0, limiter.Current(), "40 calls per second are less than half of 102")

	// 80 calls are more than half of the rate all the way up to 124, so it goes up by 2% in each of the 10 seconds.
	for range 10 {
		perSecond(80)
	}
	assert.InDelta(t, 102*math.Pow(1.02, 10), limiter.Current(), 1e-9, "80 calls per second are more than half")
}

// Raises the rate from just below the maximum. A step of 2% would go over it.
func TestAIMDRateLimiter_StopsAtMax(t *testing.T) {
	limiter := NewAIMDRateLimiter(99, 1, 100)
	limiter.OnSuccess()
	assert.Equal(t, 100.0, limiter.Current())
}

// Raises the rate to the maximum, cuts it, and checks that the next success raises it at once. The interval is an hour, so
// if it counted here, one rejection would keep the rate low for that long.
func TestAIMDRateLimiter_AtMaxDoesNotBlockRecovery(t *testing.T) {
	clk := newFakeClock()
	limiter := NewAIMDRateLimiterWithConfig(AIMDRateLimiterConfig{
		Initial:             199, // one increase from the maximum
		Min:                 10,
		Max:                 200,
		Clock:               clk,
		IncreaseInterval:    time.Hour,
		DisableBackoffMerge: true,
	})
	limiter.OnSuccess()
	assert.Equal(t, 200.0, limiter.Current())
	limiter.Backoff()
	assert.InDelta(t, 170, limiter.Current(), 1e-9, "15% less than 200, and 1e-9 for rounding")
	limiter.OnSuccess()
	assert.InDelta(t, 173.4, limiter.Current(), 1e-9, "2% more")
}

func TestAIMDRateLimiter_BoundaryConditions(t *testing.T) {
	tests := []struct {
		name    string
		initial float64
		min     float64
		max     float64
	}{
		{"zero initial", 0, 0, 100},
		{"same min and max", 50, 50, 50},
		{"initial equals min", 10, 10, 100},
		{"initial equals max", 100, 10, 100},
		{"very small values", 0.1, 0.01, 1},
		{"very large values", 10000, 1000, 50000},
		{"min greater than max swapped", 30, 100, 10},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limiter := NewAIMDRateLimiter(tt.initial, tt.min, tt.max)

			limiter.Backoff()
			limiter.OnSuccess()

			current := limiter.Current()
			lo := limiter.Min()
			hi := limiter.Max()
			if current < lo || current > hi {
				t.Errorf("Rate %f outside bounds [%f, %f]", current, lo, hi)
			}
		})
	}
}

func TestAIMDRateLimiter_Wait(t *testing.T) {
	limiter := NewAIMDRateLimiter(100, 10, 200)

	ctx := context.Background()
	if err := limiter.Wait(ctx); err != nil {
		t.Errorf("Expected Wait to succeed, got error: %v", err)
	}
}

func TestRateLimitError_Wrapping(t *testing.T) {
	baseErr := errors.New("HTTP 429: Too Many Requests")
	rle := &RateLimitError{Err: baseErr}

	if !strings.Contains(rle.Error(), "rate limit exceeded") {
		t.Errorf("Error message should contain 'rate limit exceeded'")
	}
	if !strings.Contains(rle.Error(), baseErr.Error()) {
		t.Errorf("Error message should contain base error")
	}

	if !errors.Is(rle, baseErr) {
		t.Error("RateLimitError should unwrap to base error")
	}

	rleNil := &RateLimitError{Err: nil}
	if !strings.Contains(rleNil.Error(), "<nil>") {
		t.Errorf("Should handle nil error gracefully")
	}
}

func TestIsRateLimitError_NestedErrors(t *testing.T) {
	baseErr := errors.New("connection failed")
	rle := &RateLimitError{Err: baseErr}
	wrappedErr := fmt.Errorf("wrapped: %w", rle)
	doubleWrappedErr := fmt.Errorf("double wrapped: %w", wrappedErr)

	if !IsRateLimitError(rle) {
		t.Error("Should detect direct RateLimitError")
	}
	if !IsRateLimitError(wrappedErr) {
		t.Error("Should detect wrapped RateLimitError")
	}
	if !IsRateLimitError(doubleWrappedErr) {
		t.Error("Should detect double-wrapped RateLimitError")
	}
	if IsRateLimitError(baseErr) {
		t.Error("Should not detect non-RateLimitError")
	}
	if IsRateLimitError(nil) {
		t.Error("Should handle nil error")
	}
}
