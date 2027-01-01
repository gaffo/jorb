// Tests that workers waiting in AIMDRateLimiter.Wait follow the rate when it changes, and return when they are canceled.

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

// useBurst makes the calls that can go out at once, so that the next Wait has to wait. After a quiet period, the
// limiter allows about one second's worth of calls without any wait.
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
	// Nothing shows from the outside that a worker is waiting, so give them all time to get there.
	time.Sleep(50 * time.Millisecond)
	return results, cancel
}

// Cuts the rate while workers are waiting, and checks that they slow down too. If each of them got its time when it
// started waiting, they would all still go out at the old rate, just after the API said to slow down.
func TestAIMDRateLimiter_WaitingWorkersFollowACut(t *testing.T) {
	lim := testAIMD(t, newFakeClock(), 100, 1, 100)
	useBurst(t, lim)
	// At 100 calls per second, 60 workers are in line for 0.6 seconds.
	results, _ := startWaiting(t, lim, 60)

	// Halve the rate until it is at the minimum of 1 per second.
	for lim.Current() > 1 {
		lim.Backoff()
	}

	// Each worker that gets its turn puts a result in the channel, so count how many come in after the cut.
	cut := time.Now()
	before := len(results)
	time.Sleep(400 * time.Millisecond)
	went := len(results) - before

	// At the old rate it would be about 40. At the new one it is 1 per second, plus at most 2: the worker that already
	// had its time before the cut, and one that just had its turn but wasn't counted in `before`.
	assert.LessOrEqual(t, float64(went), 2+time.Since(cut).Seconds())
}

// Raises the rate while workers are waiting, and checks that they speed up too, instead of all waiting as long as they
// would have at the old rate.
func TestAIMDRateLimiter_WaitingWorkersFollowARise(t *testing.T) {
	const workers = 30
	clk := newFakeClock()
	lim := testAIMD(t, clk, 1, 1, 100) // at this rate the workers would need 30 seconds
	useBurst(t, lim)
	results, _ := startWaiting(t, lim, workers)

	// Raise the rate to 100 per second. With testAIMD's settings it goes up at most once per millisecond, so move the fake
	// clock on each time.
	for lim.Current() < 100 {
		tickBetweenIncreases(clk)
		lim.OnSuccess()
	}

	// The first worker still waits up to a second, because it already had its time. Meanwhile calls add up at the new
	// rate, enough for all the others, so they go out right after it. The 10 seconds are for all of them together: with
	// 10 seconds each, the old rate would pass as well.
	timeout := time.After(10 * time.Second)
	for i := 0; i < workers; i++ {
		select {
		case err := <-results:
			require.NoError(t, err)
		case <-timeout:
			t.Fatal("a worker still waits at the old rate")
		}
	}
}

// Cancels workers that are waiting, like Ctrl-C does, and checks that they all return instead of holding up the
// shutdown until it would have been their turn.
func TestAIMDRateLimiter_CancelEndsTheWait(t *testing.T) {
	const workers = 10
	clk := newFakeClock()
	// One call every 100 seconds, so none of the workers gets its turn during the test.
	lim := testAIMD(t, clk, 0.01, 0.01, 100)
	useBurst(t, lim)
	results, cancel := startWaiting(t, lim, workers)

	cancel()
	timeout := time.After(10 * time.Second)
	for i := 0; i < workers; i++ {
		select {
		case err := <-results:
			require.ErrorIs(t, err, context.Canceled)
		case <-timeout:
			t.Fatal("a canceled worker still waits")
		}
	}

	// Tokens is the number of calls that may go out now. Below 0, calls that were never made would still count, and the
	// next ones would have to wait for them.
	assert.GreaterOrEqual(t, lim.lim.Tokens(), 0.0, "a canceled worker used up a call")
}

// Checks the same as TestAIMDRateLimiter_WaitingWorkersFollowACut in a real run: 500 workers share a limiter, and the
// API starts to reject calls. It then also cancels the run while workers are waiting, and checks that Exec returns.
func TestProcessor_WaitingWorkersFollowACut(t *testing.T) {
	const workers = 500
	lim := NewAIMDRateLimiterWithConfig(AIMDRateLimiterConfig{
		Initial: 200, Min: 10, Max: 200,
		IncreaseInterval:    time.Hour, // so that the rate stays low after the cut
		BackoffFactor:       0.5,       // so that the few rejections below are enough to get to the minimum
		DisableBackoffMerge: true,      // so that every rejection halves the rate, however fast they come
	})
	var calls atomic.Int64
	states := []State[struct{}, struct{}, struct{}]{
		{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  workers,
			RateLimit:    lim,
			Exec: func(ctx context.Context, _ struct{}, _ struct{}, jc struct{}) (struct{}, string, []KickRequest[struct{}], error) {
				// The first 200 calls go out at once. After that the other workers wait in line, and calls 211 to
				// 215 are rejected. That takes the rate from 200 down to the minimum of 10.
				if n := calls.Add(1); n > 210 && n <= 215 {
					return jc, TRIGGER_STATE_NEW, nil, &RateLimitError{Err: errors.New("too many requests")}
				}
				return jc, "done", nil, nil
			},
		},
		{TriggerState: "done", Terminal: true},
	}
	// Twice as many jobs as workers, so that workers are still waiting when the test counts calls and cancels.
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

	// Wait for the rejections to cut the rate, then count the calls that still go out.
	require.Eventually(t, func() bool { return calls.Load() >= 215 && lim.Current() < 15 }, 10*time.Second, time.Millisecond)
	cut := time.Now()
	before := calls.Load()
	time.Sleep(400 * time.Millisecond)
	went := calls.Load() - before

	// At the old rate of 200 per second it would be about 80, at the new one about 4. The test allows half the old rate,
	// which leaves room for a slow computer.
	assert.LessOrEqual(t, float64(went), 100*time.Since(cut).Seconds())

	// About 780 jobs are left, which would take over a minute at 10 per second. Exec must not wait for them.
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Exec did not return after the cancel")
	}
}
