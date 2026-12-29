// Command quickstart is a small, complete jorb program. The README and the
// package documentation show the same code.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gaffo/jorb"
)

const (
	stateFile   = "quickstart.state.json"
	maxAttempts = 5
)

// Every job starts in jorb.TRIGGER_STATE_NEW and ends in one of these.
const (
	stateDone     = "done"
	stateFailed   = "failed"    // still a temporary error after maxAttempts tries
	stateError    = "error"     // an error that trying again won't fix
	stateTimedOut = "timed-out" // a call took too long
)

var errTooManyRequests = errors.New("429 too many requests")

// App holds clients and other things the jobs share. It is not saved.
type App struct {
	Greet func(ctx context.Context, greeting, name string) (string, error)
}

// Overall holds settings for the whole run. It is saved with the run.
type Overall struct {
	Greeting string
}

// Job holds the input, progress and result of one job. It is saved after every step.
type Job struct {
	Name     string
	Attempts int
	Result   string
}

func main() {
	// jorb logs several lines per job at Info level. Only show warnings and errors.
	slog.SetLogLoggerLevel(slog.LevelWarn)

	// Ctrl-C cancels ctx, which makes Exec return.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	states := []jorb.State[App, Overall, Job]{
		{
			TriggerState: jorb.TRIGGER_STATE_NEW,
			Exec:         greet,
			Concurrency:  8,
			RateLimit:    jorb.NewAIMDRateLimiter(20, 1, 200), // start, min and max calls per second
			Timeout:      &jorb.Timeout{Duration: time.Minute, FailState: stateTimedOut},
		},
		{TriggerState: stateDone, Terminal: true},
		{TriggerState: stateFailed, Terminal: true},
		{TriggerState: stateError, Terminal: true},
		{TriggerState: stateTimedOut, Terminal: true},
	}

	// If there is no state file, this is a new run. If there is one, resume the run saved in it.
	_, err := os.Stat(stateFile)
	newRun := errors.Is(err, os.ErrNotExist)

	// The serializer saves the run as it goes. The run it returns is the saved one, or an empty one.
	serializer, run, err := jorb.NewJsonSerializer[Overall, Job](stateFile)
	if err != nil {
		log.Fatal(err)
	}
	if newRun {
		run.Name = "greetings"
		run.Overall = Overall{Greeting: "hello"}
		for _, name := range []string{"ada", "grace", "linus"} {
			run.AddJob(Job{Name: name})
		}
	}

	app := App{Greet: func(ctx context.Context, greeting, name string) (string, error) {
		return greeting + ", " + name, nil // call a real API here
	}}
	p, err := jorb.NewProcessor(app, states, serializer, &jorb.NilStatusListener{})
	if err != nil {
		log.Fatal(err)
	}

	// Exec returns when every job is in a terminal state, or early if ctx is canceled.
	// Close the serializer after that, never while Exec is running.
	execErr := p.Exec(ctx, run)
	if err := serializer.Close(); err != nil {
		log.Fatal(err)
	}
	if execErr != nil {
		log.Fatal("stopped early, run again to resume: ", execErr)
	}

	for _, job := range run.Jobs {
		fmt.Println(job.State, job.C.Result, job.StateErrors)
	}
}

// greet makes one call for one job, and picks the job's next state from how the call went.
func greet(ctx context.Context, app App, overall Overall, job Job) (Job, string, []jorb.KickRequest[Job], error) {
	job.Attempts++
	result, err := app.Greet(ctx, overall.Greeting, job.Name)
	switch {
	case err == nil:
		job.Result = result
		return job, stateDone, nil, nil
	case !errors.Is(err, errTooManyRequests):
		return job, stateError, nil, err
	case job.Attempts >= maxAttempts:
		return job, stateFailed, nil, &jorb.RateLimitError{Err: err}
	default:
		// Going back to the same state is a retry. RateLimitError slows down the calls of all jobs.
		return job, jorb.TRIGGER_STATE_NEW, nil, &jorb.RateLimitError{Err: err}
	}
}
