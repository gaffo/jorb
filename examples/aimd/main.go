// Command aimd shows adaptive rate limiting on its own: 100 jobs call an API
// that turns away 1 call in 10, and the limiter slows down and recovers.
//
// If it crashed, was killed, or was stopped with a second Ctrl-C, run it with
// --recover before you edit aimd.state.json. To start over, run:
//
//	rm -rf aimd.state.*
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"math/rand"

	"github.com/gaffo/jorb"
)

const stateFile = "aimd.state.json"

// Every job starts in jorb.TRIGGER_STATE_NEW and ends in one of these.
const (
	stateDone                = "done"
	stateCallAPIUnknownError = "call-api-unknown-error"
)

type AppContext struct{}
type OverallContext struct{}
type JobContext struct {
	Value int
}

// CR: for recover only do we need all the cermony of the states / etc... or could we have a simple jorb function that can do a recovery with a function on serializer... eg if recover : josnSerializer.recover(statefile) && exit this should prolly happen in a new PR along with the comments in the llm_batch example
func main() {
	recoverOnly := flag.Bool("recover", false, "bring the state file up to date after a crash or a kill, then exit")
	flag.Parse()

	// jorb logs several lines per job at Info level. Only show warnings and errors.
	slog.SetLogLoggerLevel(slog.LevelWarn)

	// The first Ctrl-C cancels ctx, which makes Exec return. A second one ends the program at once,
	// without closing the serializer.
	ctx, stop := jorb.ContextWithSignals(context.Background())
	// CR: what happens if we don't defer stop?
	defer stop()

	states := []jorb.State[AppContext, OverallContext, JobContext]{
		{
			// The jobs this entry is for: the ones whose state is "new", which is where every job starts.
			TriggerState: jorb.TRIGGER_STATE_NEW,
			// The function that does the work for one job.
			Exec: processJob,
			// How many jobs in this state can run at the same time.
			Concurrency: 5,
			// How many calls per second all those jobs make together. It starts at 10. Each RateLimitError
			// halves it, at most once per 500ms, and successful calls raise it by 1, normally at most once a
			// second. It stays between 1 and 50.
			RateLimit: jorb.NewAIMDRateLimiter(10, 1, 50),
		},
		// A terminal state is where a job stops. It needs no Exec, because its jobs are not run any more, and
		// the run is finished once every job is in a terminal state.
		{TriggerState: stateDone, Terminal: true},
		// Errors get their own terminal states, so you can see what went wrong and move those jobs back later.
		{TriggerState: stateCallAPIUnknownError, Terminal: true},
	}

	// The serializer saves the run as it goes. The run it returns is the one saved in the state file, or an
	// empty one if there is no such file.
	serializer, run, err := jorb.NewJsonSerializer[OverallContext, JobContext](stateFile)
	if err != nil {
		log.Fatal(err)
	}

	// Loading the run also reads the updates that a crash left in the logs next to the state file. Close
	// writes everything to the state file, so after this it is safe to edit.
	if *recoverOnly {
		if err := serializer.Close(); err != nil {
			log.Fatal(err)
		}
		return
	}

	// An empty run is a new one, so add its jobs. Otherwise this resumes a saved run, which has jobs already.
	if run.IsEmpty() {
		run.Name = "example-run"
		for i := 0; i < 100; i++ {
			run.AddJob(JobContext{Value: i})
		}
	}

	p, err := jorb.NewProcessor(AppContext{}, states, serializer, &jorb.NilStatusListener{})
	// This can error if you have incorrectly configured the state machine or jobs
	if err != nil {
		log.Fatal(err)
	}

	// Exec returns when every job is in a terminal state, or early if ctx is canceled.
	execErr := p.Exec(ctx, run)

	// Write the whole run to the state file. Only do this once Exec has returned, never while it is running.
	// CR: it's odd that we have to close the serializer ourselves, should this be part of p.Exec and make Close safe to double call?
	if err := serializer.Close(); err != nil {
		log.Fatal(err)
	}
	if execErr != nil {
		log.Fatal("stopped early, run again to resume: ", execErr)
	}
	fmt.Println("All jobs completed!")
}

// processJob makes one API call for one job.
func processJob(ctx context.Context, ac AppContext, oc OverallContext, jc JobContext) (JobContext, string, []jorb.KickRequest[JobContext], error) {
	retryable, err := callAPI(jc.Value)

	// We hit the rate limit. RateLimitError makes the limiter slow down for all jobs, and returning the same
	// state sends this job back to try again.
	if err != nil && retryable {
		return jc, jorb.TRIGGER_STATE_NEW, nil, &jorb.RateLimitError{Err: err}
	}

	// Best practice: stop a job that hits an error you don't know, so the others can go on. Once you have
	// fixed the program, edit the state file to move the jobs in this state back to "new".
	if err != nil {
		return jc, stateCallAPIUnknownError, nil, err
	}
	return jc, stateDone, nil, nil
}

// callAPI stands in for a real API. It turns away 1 call in 10. If it fails, retryable says whether the same
// call can work later.
func callAPI(value int) (retryable bool, err error) {
	if rand.Float64() < 0.1 {
		return true, fmt.Errorf("429 too many requests for job %d", value)
	}
	return false, nil
}
