package jorb

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useBurst makes the calls that can go out at once, so that the next Wait has to wait.
func useBurst(t *testing.T, lim *AIMDRateLimiter) {
	t.Helper()
	for lim.lim.Tokens() >= 1 {
		require.NoError(t, lim.Wait(context.Background()))
	}
}

// startWaiting starts workers that each call Wait once, and gives them time to get in line. The results come out of the
// returned channel. Workers still waiting at the end of the test are canceled.
func startWaiting(t *testing.T, lim *AIMDRateLimiter, workers int) (results chan error, cancel context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	results = make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func() { results <- lim.Wait(ctx) }()
	}
	time.Sleep(50 * time.Millisecond)
	return results, cancel
}

func TestAIMDRateLimiter_WaitingWorkersFollowACut(t *testing.T) {
	lim := testAIMD(t, newFakeClock(), 100, 1, 100)
	useBurst(t, lim)
	results, _ := startWaiting(t, lim, 60)

	for lim.Current() > 1 {
		lim.Backoff()
	}
	cut := time.Now()
	before := len(results)
	time.Sleep(400 * time.Millisecond)
	went := len(results) - before

	// At the old rate it would be about 40. One more can be allowed already, and one can be on its way.
	assert.LessOrEqual(t, float64(went), 2+time.Since(cut).Seconds())
}

func TestAIMDRateLimiter_WaitingWorkersFollowARise(t *testing.T) {
	const workers = 30
	clk := newFakeClock()
	lim := testAIMD(t, clk, 1, 1, 100) // at this rate the workers would need 30 seconds
	useBurst(t, lim)
	results, _ := startWaiting(t, lim, workers)

	for lim.Current() < 100 {
		tickBetweenIncreases(clk)
		lim.OnSuccess()
	}
	timeout := time.After(10 * time.Second) // for all workers together
	for i := 0; i < workers; i++ {
		select {
		case err := <-results:
			require.NoError(t, err)
		case <-timeout:
			t.Fatal("a worker still waits at the old rate")
		}
	}
}

func TestAIMDRateLimiter_CancelEndsTheWait(t *testing.T) {
	const workers = 10
	clk := newFakeClock()
	lim := testAIMD(t, clk, 0.01, 0.01, 100)
	useBurst(t, lim)
	results, cancel := startWaiting(t, lim, workers)

	cancel()
	for i := 0; i < workers; i++ {
		select {
		case err := <-results:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(10 * time.Second):
			t.Fatal("a canceled worker still waits")
		}
	}
	assert.GreaterOrEqual(t, lim.lim.Tokens(), 0.0, "a canceled worker used up a call")
}

func TestProcessor_WaitingWorkersFollowACut(t *testing.T) {
	const workers = 500
	lim := NewAIMDRateLimiterWithConfig(AIMDRateLimiterConfig{
		Initial: 200, Min: 10, Max: 200,
		IncreaseInterval:    time.Hour,
		DisableBackoffMerge: true,
	})
	var calls atomic.Int64
	states := []State[struct{}, struct{}, struct{}]{
		{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  workers,
			RateLimit:    lim,
			Exec: func(ctx context.Context, _ struct{}, _ struct{}, jc struct{}) (struct{}, string, []KickRequest[struct{}], error) {
				// The first 200 calls go out at once. After that the other workers wait in line.
				if n := calls.Add(1); n > 210 && n <= 215 {
					return jc, TRIGGER_STATE_NEW, nil, &RateLimitError{Err: errors.New("too many requests")}
				}
				return jc, "done", nil, nil
			},
		},
		{TriggerState: "done", Terminal: true},
	}
	r := NewRun[struct{}, struct{}]("cut", struct{}{})
	for i := 0; i < 2*workers; i++ {
		r.AddJob(struct{}{})
	}
	p, err := NewProcessor(struct{}{}, states, nil, nil)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Exec(ctx, r) }()

	require.Eventually(t, func() bool { return calls.Load() >= 215 && lim.Current() < 15 }, 10*time.Second, time.Millisecond)
	cut := time.Now()
	before := calls.Load()
	time.Sleep(400 * time.Millisecond)
	went := calls.Load() - before
	// At the old rate of 200 per second it would be about 80. Half of that leaves room for a slow computer.
	assert.LessOrEqual(t, float64(went), 100*time.Since(cut).Seconds())

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Exec did not return after the cancel")
	}
}
