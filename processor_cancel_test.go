package jorb

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

// waitingListener makes the first status update wait until release is closed.
type waitingListener struct {
	started chan struct{} // closed when the first update begins
	once    sync.Once
	release chan struct{}
}

func (l *waitingListener) StatusUpdate([]StatusCount) {
	l.once.Do(func() { close(l.started) })
	<-l.release
}

// Test that results that are still in returnChan when the run is canceled are saved before Exec returns.
func TestProcessor_CancelSavesWaitingResults(t *testing.T) {
	const jobs = 600
	states := []State[struct{}, struct{}, struct{}]{
		{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  jobs,
			Exec: func(ctx context.Context, _ struct{}, _ struct{}, jc struct{}) (struct{}, string, []KickRequest[struct{}], error) {
				return jc, "done", nil, nil
			},
		},
		{TriggerState: "done", Terminal: true},
	}
	// When the processor is let go after the cancel, it either stops at once or first reads the results. Go picks one
	// at random, so try a few times to get both.
	for i := 0; i < 8; i++ {
		r := NewRun[struct{}, struct{}]("cancel", struct{}{})
		for j := 0; j < jobs; j++ {
			r.AddJob(struct{}{})
		}
		listener := &waitingListener{started: make(chan struct{}), release: make(chan struct{})}
		p, err := NewProcessor(struct{}{}, states, &NilSerializer[struct{}, struct{}]{}, listener)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- p.Exec(ctx, r) }()

		// The processor sends its first status update before it reads any results. The listener holds it there, so the
		// results of all jobs pile up in returnChan.
		<-listener.started
		allHandedBack := func() bool { return len(p.returnChan) == jobs }
		handedBack := assert.Eventually(t, allHandedBack, 10*time.Second, time.Millisecond, "workers are stuck handing back results")
		// Cancel while the processor is still held, and only then let it go.
		cancel()
		close(listener.release)
		require.ErrorIs(t, <-done, context.Canceled)
		require.True(t, handedBack) // checked only now, so that a failure doesn't leave Exec running
		for _, job := range r.Jobs {
			require.Equal(t, "done", job.State)
		}
	}
}

// Test that jobs that finish after a cancel are saved. All workers return at once after the processor has stopped
// reading results, so none of them may crash or get stuck.
func TestProcessor_CancelSavesJobsThatFinish(t *testing.T) {
	const jobs = 600
	var running sync.WaitGroup // done when every job is inside Exec
	running.Add(jobs)
	states := []State[struct{}, struct{}, string]{
		{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  jobs,
			Exec: func(ctx context.Context, _ struct{}, _ struct{}, jc string) (string, string, []KickRequest[string], error) {
				// Every job has its own worker, so all of them wait here together until the run is canceled.
				running.Done()
				<-ctx.Done()
				// Give the processor time to see the cancel and stop reading results.
				time.Sleep(5 * time.Millisecond)
				// No error, so this job is finished and must be saved, together with the job it kicks.
				return jc, "done", []KickRequest[string]{{C: "kicked", State: TRIGGER_STATE_NEW}}, nil
			},
		},
		{TriggerState: "done", Terminal: true},
	}
	r := NewRun[struct{}, string]("cancel", struct{}{})
	for i := 0; i < jobs; i++ {
		r.AddJob("parent")
	}
	p, err := NewProcessor(struct{}{}, states, &NilSerializer[struct{}, string]{}, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Exec(ctx, r) }()
	running.Wait()
	cancel()
	// A worker that gets stuck sending its result would make Exec wait for it forever.
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("Exec did not return after its context was canceled")
	}

	require.Len(t, r.Jobs, 2*jobs, "the jobs kicked by saved jobs must be saved too")
	for _, job := range r.Jobs {
		if job.C == "parent" {
			require.Equal(t, "done", job.State)
		} else {
			require.Equal(t, TRIGGER_STATE_NEW, job.State) // saved, but not started after the cancel
		}
	}
}

// A run can be canceled at the same moment as a state's Timeout expires. Each job must then either count as timed
// out or keep its state. It must never move to the state that Exec returned together with the timeout error.
func TestProcessor_CancelWhileJobsTimeOut(t *testing.T) {
	const jobs = 200
	const timeout = 5 * time.Millisecond
	states := []State[struct{}, struct{}, struct{}]{
		{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  jobs,
			Timeout:      &Timeout{Duration: timeout, FailState: "timed-out"},
			Exec: func(ctx context.Context, _ struct{}, _ struct{}, jc struct{}) (struct{}, string, []KickRequest[struct{}], error) {
				// ctx ends when this job's Timeout is up or when the run is canceled, whichever comes first. The error
				// says which: DeadlineExceeded or Canceled.
				<-ctx.Done()
				// A job that returns an ordinary error still goes to the state it returns. Here that would be "done",
				// which is wrong for both a timeout and a cancel.
				return jc, "done", nil, ctx.Err()
			},
		},
		{TriggerState: "done", Terminal: true},
		{TriggerState: "timed-out", Terminal: true},
	}
	for i := 0; i < 100; i++ {
		r := NewRun[struct{}, struct{}]("cancel", struct{}{})
		for j := 0; j < jobs; j++ {
			r.AddJob(struct{}{})
		}
		p, err := NewProcessor(struct{}{}, states, &NilSerializer[struct{}, struct{}]{}, nil)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		// Each job's Timeout starts when its Exec starts, so the 200 jobs time out at slightly different moments. Cancel
		// the run around then, up to 0.9ms later from round to round, so that some jobs time out before the cancel and
		// some don't.
		time.AfterFunc(timeout+time.Duration(i%10)*100*time.Microsecond, cancel)
		_ = p.Exec(ctx, r) // nil if Exec was done before the cancel
		cancel()
		for _, job := range r.Jobs {
			require.Contains(t, []string{TRIGGER_STATE_NEW, "timed-out"}, job.State)
			if job.State == TRIGGER_STATE_NEW { // interrupted by the cancel, so nothing about the job was saved
				require.Empty(t, job.StateErrors)
			}
		}
	}
}

// Jobs that are waiting for the rate limiter when the run is canceled must not start.
func TestProcessor_CancelDoesNotStartRateLimitedJobs(t *testing.T) {
	var started atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	states := []State[struct{}, struct{}, struct{}]{
		{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  20,                                        // one worker runs the job that is let through, the other 19 wait for the limiter
			RateLimit:    rate.NewLimiter(rate.Every(time.Hour), 1), // lets one job through
			Exec: func(context.Context, struct{}, struct{}, struct{}) (struct{}, string, []KickRequest[struct{}], error) {
				started.Add(1)
				time.Sleep(20 * time.Millisecond) // time for the other 19 workers to reach the limiter
				// The cancel also ends the wait of the other 19. They must stop then, and not run Exec.
				cancel()
				return struct{}{}, "done", nil, nil
			},
		},
		{TriggerState: "done", Terminal: true},
	}
	r := NewRun[struct{}, struct{}]("cancel", struct{}{})
	for i := 0; i < 100; i++ {
		r.AddJob(struct{}{})
	}
	p, err := NewProcessor(struct{}{}, states, &NilSerializer[struct{}, struct{}]{}, nil)
	require.NoError(t, err)
	require.ErrorIs(t, p.Exec(ctx, r), context.Canceled)
	require.EqualValues(t, 1, started.Load())
}

// Jobs that are waiting for the rate limiter must keep waiting when the run's context has a deadline, and not start
// when the deadline passes.
func TestProcessor_DeadlineDoesNotStartRateLimitedJobs(t *testing.T) {
	var started atomic.Int64 // how many times Exec was called
	// The limiter lets one job through per hour. Allow uses up the first turn, so every job has to wait for hours.
	limiter := rate.NewLimiter(rate.Every(time.Hour), 1)
	require.True(t, limiter.Allow())
	states := []State[struct{}, struct{}, struct{}]{
		{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  20,
			RateLimit:    limiter,
			Exec: func(context.Context, struct{}, struct{}, struct{}) (struct{}, string, []KickRequest[struct{}], error) {
				started.Add(1)
				return struct{}{}, "done", nil, nil
			},
		},
		{TriggerState: "done", Terminal: true},
	}
	r := NewRun[struct{}, struct{}]("deadline", struct{}{})
	for i := 0; i < 100; i++ {
		r.AddJob(struct{}{})
	}
	p, err := NewProcessor(struct{}{}, states, &NilSerializer[struct{}, struct{}]{}, nil)
	require.NoError(t, err)
	// The run ends after 100ms, long before any job's turn. If the limiter knew that, it would tell the workers at once
	// that waiting is pointless, and jorb would run their jobs right away.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	// The jobs keep Exec waiting until the deadline. It would return nil if they had all run.
	require.ErrorIs(t, p.Exec(ctx, r), context.DeadlineExceeded)
	require.Zero(t, started.Load())
}
