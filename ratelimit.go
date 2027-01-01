package jorb

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

var _ RateLimiter = (*AIMDRateLimiter)(nil)

const (
	defaultIncreaseFactor   = 1.02
	minIncrease             = 0.5 // calls per second, because 2% of a very low rate is next to nothing
	defaultIncreaseInterval = time.Second
	defaultBackoffFactor    = 0.85
	defaultBackoffDebounce  = 500 * time.Millisecond
	minRate                 = 1e-9 // lowest rate allowed, because with a rate of 0 Wait fails once the burst is used up
)

// Clock tells an [AIMDRateLimiter] the time when it decides whether to change its rate. Tests can use a fake one to
// move time forward without sleeping. It has no effect on Wait, which always uses the real time.
type Clock interface {
	Now() time.Time
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

var _ Clock = wallClock{}

func clockOrDefault(c Clock) Clock {
	if c == nil {
		return wallClock{}
	}
	return c
}

// BackoffRateLimiter can be implemented by a state's RateLimit to change its speed depending on how the calls go,
// like [AIMDRateLimiter]. Workers call these methods at the same time, so they must be safe for that.
type BackoffRateLimiter interface {
	// Backoff is called when Exec returned a [RateLimitError], but not if the call timed out. If the run was
	// canceled, it isn't always called.
	Backoff()
	// OnSuccess is called when Exec returned no error.
	OnSuccess()
}

// RateLimitError tells jorb that a call hit a rate limit. Return it from Exec, with the same state to try again.
// If the state's RateLimit is a [BackoffRateLimiter], it slows down.
type RateLimitError struct {
	Err error
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("rate limit exceeded: %v", e.Err)
}

func (e *RateLimitError) Unwrap() error {
	return e.Err
}

// IsRateLimitError checks if an error is a RateLimitError (including wrapped).
func IsRateLimitError(err error) bool {
	var rle *RateLimitError
	return errors.As(err, &rle)
}

// AIMDRateLimiterConfig holds the settings for [NewAIMDRateLimiterWithConfig]. Only Initial, Min and Max need to be
// set. The defaults of the rest are meant for an API whose limit you don't know.
type AIMDRateLimiterConfig struct {
	// Initial is the rate to start at, and Min and Max are the limits it stays between, all in calls per second.
	//
	// Start low if you don't know the API's limit: from 10 it takes about 2 minutes to reach 100, and 4 to reach
	// 1,000. Starting too high gets many calls rejected at once, and some APIs block clients for that.
	Initial float64
	Min     float64
	Max     float64

	// IncreaseFactor is what the rate is multiplied by when it goes up, once per IncreaseInterval. 0 means 1.02,
	// which is 2% more. It always goes up by at least 0.5 calls per second. Values of 1 or less count as 0.
	//
	// With 1.05 the limiter finds a new limit faster, but more calls are rejected. Only use that if the API doesn't
	// block clients that hit its limit often. If it does, and you have hundreds of calls open at once, use 1.005:
	// with 2%, each step is then so many calls that they can get you blocked.
	IncreaseFactor float64
	// IncreaseInterval is the shortest time between two increases, unless a Backoff came in between. 0 means 1
	// second.
	IncreaseInterval time.Duration

	// BackoffFactor is what the rate is multiplied by when a call hits the limit. 0 means 0.85, which is 15% less.
	// With a lower one the limiter stays further below the limit, so it is slower, and fewer calls are rejected.
	// 0.5 is good for an API with a quota per minute. Values outside 0 to 1 count as 0.
	BackoffFactor float64

	// BackoffDebounce is how long further Backoff calls are ignored after one that counted, so that several
	// jobs hitting the same limit together lower the rate only once. 0 means 500ms.
	BackoffDebounce time.Duration
	// DisableBackoffMerge makes every Backoff call lower the rate. BackoffDebounce is then not used.
	DisableBackoffMerge bool

	// Clock is only needed in tests. Nil uses the real time.
	Clock Clock

	// Logger gets a debug line for every rate change. Nil turns that off.
	Logger *slog.Logger
}

// AIMDRateLimiter is a rate limiter that finds the right speed by itself. While calls succeed it makes the rate 2%
// higher every second, and when a call hits the API's limit it makes it 15% lower. So it keeps testing the limit, and
// a few rejected calls are normal. It is based on AIMD (additive increase, multiplicative decrease), the way TCP finds
// its speed, but goes up by a percentage so that it doesn't take hours to reach a high limit.
//
// Set it as a state's RateLimit and return a [RateLimitError] from Exec when a call hits the limit.
type AIMDRateLimiter struct {
	waitMu sync.Mutex    // held by the one worker that waits for lim, see Wait
	lim    *rate.Limiter // does the actual waiting, at the current rate
	clock  Clock
	mu     sync.Mutex // guards current, lastBackoff, lastIncrease and successes

	current float64
	min     float64
	max     float64

	increaseFactor   float64
	increaseInterval time.Duration

	backoffFactor           float64
	backoffDebounceDisabled bool
	backoffDebounce         time.Duration

	lastBackoff  time.Time
	lastIncrease time.Time // when the rate last went up, or could have but wasn't used enough
	successes    float64   // since lastIncrease

	log *slog.Logger
}

// NewAIMDRateLimiter creates a limiter that starts at initial calls per second and stays between min and max. If you
// don't know the API's limit, start low, for example with NewAIMDRateLimiter(10, 1, 1000). It speeds up by 2% at most
// once per second and slows down by 15% at most once per 500ms. If min is above max they are swapped, and an initial
// rate outside them is moved to the nearest one.
func NewAIMDRateLimiter(initial, min, max float64) *AIMDRateLimiter {
	return NewAIMDRateLimiterWithConfig(AIMDRateLimiterConfig{
		Initial: initial,
		Min:     min,
		Max:     max,
	})
}

// NewAIMDRateLimiterWithConfig is like [NewAIMDRateLimiter], but also lets you set how fast the rate changes, the
// clock and the logger.
func NewAIMDRateLimiterWithConfig(cfg AIMDRateLimiterConfig) *AIMDRateLimiter {
	initial, minR, maxR := normalizeAIMDRates(cfg.Initial, cfg.Min, cfg.Max)

	incFactor := cfg.IncreaseFactor
	if incFactor <= 1 {
		incFactor = defaultIncreaseFactor
	}

	incInterval := cfg.IncreaseInterval
	if incInterval == 0 {
		incInterval = defaultIncreaseInterval
	}

	backoffFactor := cfg.BackoffFactor
	if backoffFactor <= 0 || backoffFactor >= 1 {
		backoffFactor = defaultBackoffFactor
	}

	backoffOff := cfg.DisableBackoffMerge
	backoffDeb := cfg.BackoffDebounce
	if backoffOff {
		backoffDeb = 0
	} else if backoffDeb == 0 {
		backoffDeb = defaultBackoffDebounce
	}

	clk := clockOrDefault(cfg.Clock)

	a := &AIMDRateLimiter{
		lim:                     rate.NewLimiter(rate.Limit(initial), burstForRate(initial)),
		clock:                   clk,
		current:                 initial,
		min:                     minR,
		max:                     maxR,
		increaseFactor:          incFactor,
		increaseInterval:        incInterval,
		backoffFactor:           backoffFactor,
		backoffDebounceDisabled: backoffOff,
		backoffDebounce:         backoffDeb,
		log:                     cfg.Logger,
	}
	a.applyLimiterSettingsLocked()
	return a
}

// Wait blocks until the next call may go out, or returns an error once ctx is canceled.
//
// lim picks the time of a call when its wait starts, and keeps to it even if the rate changes. So only one worker at a
// time waits for lim, and the others wait for waitMu. They get their time after that, at the rate of that moment.
//
// This doesn't hold up a shutdown. A cancel ends the wait for lim at once, and the workers behind it, which are
// canceled too, then return one after the other without waiting. Only if two runs share a limiter can a canceled
// worker have to wait, for the workers of the other run that are ahead of it.
func (a *AIMDRateLimiter) Wait(ctx context.Context) error {
	a.waitMu.Lock()
	defer a.waitMu.Unlock()
	return a.lim.Wait(ctx)
}

// Backoff multiplies the rate by BackoffFactor, but doesn't go below the minimum. Calls that come within
// BackoffDebounce of the last one that counted are ignored, unless DisableBackoffMerge is set. The first OnSuccess
// after it raises the rate at once, without waiting for IncreaseInterval.
func (a *AIMDRateLimiter) Backoff() {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := a.clock.Now()
	if !a.backoffDebounceDisabled && !a.lastBackoff.IsZero() && now.Sub(a.lastBackoff) < a.backoffDebounce {
		return
	}
	a.lastBackoff = now

	a.lastIncrease = time.Time{}

	oldRate := a.current
	a.current *= a.backoffFactor
	if a.current < a.min {
		a.current = a.min
	}
	a.applyLimiterSettingsLocked()
	a.logTransition("AIMD backoff", oldRate, a.current)
}

// OnSuccess raises the rate, but not above the maximum. It then does nothing until IncreaseInterval has passed or
// Backoff has lowered the rate.
//
// The rate doesn't go up while fewer than half the calls it allows succeed. Otherwise it would climb far above the
// API's limit while there are few jobs, and the next rush of jobs would hit it.
func (a *AIMDRateLimiter) OnSuccess() {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.current >= a.max {
		return
	}

	now := a.clock.Now()
	a.successes++
	since := now.Sub(a.lastIncrease)
	if !a.lastIncrease.IsZero() && since < a.increaseInterval {
		return
	}
	used := a.lastIncrease.IsZero() || a.successes >= since.Seconds()*a.current/2
	a.lastIncrease = now
	a.successes = 0
	if !used {
		return
	}

	oldRate := a.current
	a.current += max(minIncrease, a.current*(a.increaseFactor-1))
	if a.current > a.max {
		a.current = a.max
	}
	if a.current == oldRate {
		return
	}
	a.applyLimiterSettingsLocked()
	a.logTransition("AIMD success", oldRate, a.current)
}

// Current returns the rate the limiter is using now, in calls per second.
func (a *AIMDRateLimiter) Current() float64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.current
}

// Min returns the configured minimum rate.
func (a *AIMDRateLimiter) Min() float64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.min
}

// Max returns the configured maximum rate.
func (a *AIMDRateLimiter) Max() float64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.max
}

// applyLimiterSettingsLocked passes the current rate on to lim. The caller must hold mu, except while the limiter
// is being created.
func (a *AIMDRateLimiter) applyLimiterSettingsLocked() {
	a.lim.SetLimit(rate.Limit(a.current))
	// The burst is how many calls can go out at once after a quiet period, here about one second's worth.
	a.lim.SetBurst(burstForRate(a.current))
}

func (a *AIMDRateLimiter) logTransition(msg string, oldR, newR float64) {
	if a.log == nil {
		return
	}
	a.log.Debug(msg, "oldRate", oldR, "newRate", newR)
}

// normalizeAIMDRates corrects rates that can't work. It swaps min and max if they are the wrong way round, raises
// both to at least minRate, and moves initial to the nearest one if it is outside them.
func normalizeAIMDRates(initial, minV, maxV float64) (float64, float64, float64) {
	if minV > maxV {
		minV, maxV = maxV, minV
	}
	if minV < minRate {
		minV = minRate
	}
	if maxV < minV {
		maxV = minV
	}
	if initial <= 0 || initial < minV {
		initial = minV
	}
	if initial > maxV {
		initial = maxV
	}
	return initial, minV, maxV
}

// burstForRate returns the rate rounded up, and at least 1, because with a burst of 0 every Wait fails.
func burstForRate(r float64) int {
	if r <= 0 {
		return 1
	}
	b := int(math.Ceil(r))
	if b < 1 {
		return 1
	}
	return b
}
