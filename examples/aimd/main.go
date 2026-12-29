// Command aimd shows adaptive rate limiting on its own: 100 jobs call an API
// that turns away 1 call in 10, and the limiter slows down and recovers.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"math/rand"
	"os"
	"os/signal"
	"syscall"

	"github.com/gaffo/jorb"
)

const (
	stateFile   = "aimd.state.json"
	maxAttempts = 5
)

// Every job starts in jorb.TRIGGER_STATE_NEW and ends in one of these.
const (
	stateDone   = "done"
	stateFailed = "failed" // still rate limited after maxAttempts tries
)

type AppContext struct{}
type OverallContext struct{}
type JobContext struct {
	Value    int
	Attempts int
}

func main() {
	// jorb logs several lines per job at Info level. Only show warnings and errors.
	slog.SetLogLoggerLevel(slog.LevelWarn)

	// Ctrl-C cancels ctx, which makes Exec return.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	states := []jorb.State[AppContext, OverallContext, JobContext]{
		{
			TriggerState: jorb.TRIGGER_STATE_NEW,
			Exec:         processJob,
			Concurrency:  5,
			RateLimit:    jorb.NewAIMDRateLimiter(10, 1, 50), // start, min and max calls per second
		},
		{TriggerState: stateDone, Terminal: true},
		{TriggerState: stateFailed, Terminal: true},
	}

	// If there is no state file, this is a new run. If there is one, resume the run saved in it.
	_, err := os.Stat(stateFile)
	newRun := errors.Is(err, os.ErrNotExist)

	// The serializer saves the run as it goes. The run it returns is the saved one, or an empty one.
	serializer, run, err := jorb.NewJsonSerializer[OverallContext, JobContext](stateFile)
	if err != nil {
		log.Fatal(err)
	}
	if newRun {
		run.Name = "example-run"
		for i := 0; i < 100; i++ {
			run.AddJob(JobContext{Value: i})
		}
	}

	p, err := jorb.NewProcessor(AppContext{}, states, serializer, &jorb.NilStatusListener{})
	if err != nil {
		log.Fatal(err)
	}

	// Close the serializer once Exec has returned, never while it is running.
	execErr := p.Exec(ctx, run)
	if err := serializer.Close(); err != nil {
		log.Fatal(err)
	}
	if execErr != nil {
		log.Fatal("stopped early, run again to resume: ", execErr)
	}
	fmt.Println("All jobs completed!")
}

// processJob stands in for an API call that is rate limited 1 time in 10.
func processJob(ctx context.Context, ac AppContext, oc OverallContext, jc JobContext) (JobContext, string, []jorb.KickRequest[JobContext], error) {
	jc.Attempts++
	if rand.Float64() >= 0.1 {
		return jc, stateDone, nil, nil
	}
	err := &jorb.RateLimitError{Err: fmt.Errorf("429 for job %d", jc.Value)}
	if jc.Attempts >= maxAttempts {
		return jc, stateFailed, nil, err
	}
	return jc, jorb.TRIGGER_STATE_NEW, nil, err
}
