// Package jorb runs large batches of jobs on one machine. Each job moves through
// a series of states, and each state has its own function, concurrency limit,
// rate limit and timeout. Progress is saved to disk, so a run can be stopped and
// resumed. It needs no queue, broker, database or cluster.
//
// Typical uses are thousands of LLM or other API calls that must slow down on
// HTTP 429, crawls, migrations, and code changes across many repositories (check
// out, edit, build, open a review).
//
// # How it works
//
// A [Run] is one batch. It holds every [Job], and each job has the name of the
// state it is in. A [State] says what to do with the jobs in that state: its Exec
// function does one step of work and returns the job's updated data, the name of
// the next state, any new jobs to start, and an error to record. A state marked
// Terminal is an end point: jobs that reach it are not run any more.
// [Processor.Exec] runs jobs until all of them are in a terminal state.
//
// Your program defines three types, which every Exec function receives:
//
//   - The app context (AC) holds what the jobs share while the program runs, such
//     as API clients. It is never saved. Many Exec calls use it at the same time,
//     so it must be safe for that.
//   - The overall context (OC) holds settings for the whole run, such as a work
//     directory or a system prompt. It is saved with the run, and a resumed run
//     gets the saved one. Treat it as read-only while the run executes.
//   - The job context (JC) holds one job's input, progress and results, with the
//     fields that any of its states need. Exec gets a copy, changes it and returns
//     it. It is saved as JSON after every step, so keep it to plain data in
//     exported fields.
//
// # A complete program
//
// This program is examples/quickstart in the repository.
//
//	package main
//
//	import (
//		"context"
//		"errors"
//		"fmt"
//		"log"
//		"log/slog"
//		"os"
//		"os/signal"
//		"syscall"
//		"time"
//
//		"github.com/gaffo/jorb"
//	)
//
//	const (
//		stateFile   = "quickstart.state.json"
//		maxAttempts = 5
//	)
//
//	// Every job starts in jorb.TRIGGER_STATE_NEW and ends in one of these.
//	const (
//		stateDone     = "done"
//		stateFailed   = "failed"    // still a temporary error after maxAttempts tries
//		stateError    = "error"     // an error that trying again won't fix
//		stateTimedOut = "timed-out" // a call took too long
//	)
//
//	var errTooManyRequests = errors.New("429 too many requests")
//
//	// App holds clients and other things the jobs share. It is not saved.
//	type App struct {
//		Greet func(ctx context.Context, greeting, name string) (string, error)
//	}
//
//	// Overall holds settings for the whole run. It is saved with the run.
//	type Overall struct {
//		Greeting string
//	}
//
//	// Job holds the input, progress and result of one job. It is saved after every step.
//	type Job struct {
//		Name     string
//		Attempts int
//		Result   string
//	}
//
//	func main() {
//		// jorb logs several lines per job at Info level. Only show warnings and errors.
//		slog.SetLogLoggerLevel(slog.LevelWarn)
//
//		// Ctrl-C cancels ctx, which makes Exec return.
//		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
//		defer stop()
//
//		states := []jorb.State[App, Overall, Job]{
//			{
//				TriggerState: jorb.TRIGGER_STATE_NEW,
//				Exec:         greet,
//				Concurrency:  8,
//				RateLimit:    jorb.NewAIMDRateLimiter(20, 1, 200), // start, min and max calls per second
//				Timeout:      &jorb.Timeout{Duration: time.Minute, FailState: stateTimedOut},
//			},
//			{TriggerState: stateDone, Terminal: true},
//			{TriggerState: stateFailed, Terminal: true},
//			{TriggerState: stateError, Terminal: true},
//			{TriggerState: stateTimedOut, Terminal: true},
//		}
//
//		// If there is no state file, this is a new run. If there is one, resume the run saved in it.
//		_, err := os.Stat(stateFile)
//		newRun := errors.Is(err, os.ErrNotExist)
//
//		// The serializer saves the run as it goes. The run it returns is the saved one, or an empty one.
//		serializer, run, err := jorb.NewJsonSerializer[Overall, Job](stateFile)
//		if err != nil {
//			log.Fatal(err)
//		}
//		if newRun {
//			run.Name = "greetings"
//			run.Overall = Overall{Greeting: "hello"}
//			for _, name := range []string{"ada", "grace", "linus"} {
//				run.AddJob(Job{Name: name})
//			}
//		}
//
//		app := App{Greet: func(ctx context.Context, greeting, name string) (string, error) {
//			return greeting + ", " + name, nil // call a real API here
//		}}
//		p, err := jorb.NewProcessor(app, states, serializer, &jorb.NilStatusListener{})
//		if err != nil {
//			log.Fatal(err)
//		}
//
//		// Exec returns when every job is in a terminal state, or early if ctx is canceled.
//		// Close the serializer after that, never while Exec is running.
//		execErr := p.Exec(ctx, run)
//		if err := serializer.Close(); err != nil {
//			log.Fatal(err)
//		}
//		if execErr != nil {
//			log.Fatal("stopped early, run again to resume: ", execErr)
//		}
//
//		for _, job := range run.Jobs {
//			fmt.Println(job.State, job.C.Result, job.StateErrors)
//		}
//	}
//
//	// greet makes one call for one job, and picks the job's next state from how the call went.
//	func greet(ctx context.Context, app App, overall Overall, job Job) (Job, string, []jorb.KickRequest[Job], error) {
//		job.Attempts++
//		result, err := app.Greet(ctx, overall.Greeting, job.Name)
//		switch {
//		case err == nil:
//			job.Result = result
//			return job, stateDone, nil, nil
//		case !errors.Is(err, errTooManyRequests):
//			return job, stateError, nil, err
//		case job.Attempts >= maxAttempts:
//			return job, stateFailed, nil, &jorb.RateLimitError{Err: err}
//		default:
//			// Going back to the same state is a retry. RateLimitError slows down the calls of all jobs.
//			return job, jorb.TRIGGER_STATE_NEW, nil, &jorb.RateLimitError{Err: err}
//		}
//	}
//
// # States
//
// Always make [TRIGGER_STATE_NEW] the first state, and add jobs with [Run.AddJob],
// which starts them there. [Run.AddJobWithState] puts a job straight into a later
// state. That is mostly useful in tests, to try one step without running the ones
// before it.
//
// Declare the other state names as constants: a job sent to a name that isn't in
// the list of states crashes the program.
//
// Keep each state to one small step. A code change could have separate states for
// editing files, git add, git commit and git push. When a step fails, the job's
// state then says exactly where, and you can run that step again without
// repeating the ones before it.
//
// # New runs and resuming
//
// Use the state file to tell a new run from one to resume, as the program above
// does. If the file doesn't exist, add the jobs. If it does, [NewJsonSerializer]
// returns the saved run with all its jobs, so don't add them again. To start over,
// delete the state file and the files next to it that share its name, here
// quickstart.state.*.
//
// Resuming runs every job that is not in a terminal state, from the state it was
// saved in. If every job is already in a terminal state, Exec returns right away.
// Create a new [Processor] for each call to Exec.
//
// # Errors
//
// An error returned from Exec is added to the job's StateErrors, under the state
// that returned it. It does not decide where the job goes: the returned state
// does. StateErrors keeps every error, including the ones from tries that were
// followed by a success.
//
//   - If the error is temporary, such as a 429 or a 503, return the same state to
//     try again. Count the tries in the job context and give up after a few by
//     moving the job to a terminal state such as "failed". jorb does not limit
//     retries itself, and does not wait between them unless the state has a
//     RateLimit.
//   - If trying again won't help, or you don't know what the error is, move the
//     job straight to its own terminal state, such as "error".
//
// Separate end states show at a glance what happened to each job, and let you
// send just one group back to be run again.
//
// # Rate limits
//
// Set State.RateLimit to a *rate.Limiter from golang.org/x/time/rate for a fixed
// rate, or to an [AIMDRateLimiter] when you don't know the API's limit or it
// changes. All jobs in the state share it, and every try waits for it.
//
// When the API says to slow down, return a [RateLimitError]. An AIMDRateLimiter
// then halves its rate, by default at most once per 500ms. Successful
// calls raise it again, by at most 1 call per second every second.
//
// # Timeouts
//
// State.Timeout limits how long one Exec call may take, not counting the wait for
// the rate limit. Pass ctx on to the calls you make and return their error. When
// the time is up, that error moves the job to the timeout's FailState, whichever
// state Exec returned, and StateErrors records "timed out after" and the limit.
// An Exec that ignores ctx is not interrupted.
//
// # Running failed jobs again
//
// The state file is JSON, so you can send jobs back by finding and replacing
// their state. This sends every failed job back to the start:
//
//	sed -i.bak 's/"State":"failed"/"State":"new"/g' quickstart.state.json
//
// Only edit the file after the program has exited cleanly, with [JsonSerializer.Close]
// called. If it was killed, there can be a log of updates next to the state file,
// and the next start applies that log over your edit. In that case, run the
// program and stop it cleanly first.
//
// The rest of the job is kept, including its count of tries. Reset that too if
// the job should get all of its tries again.
//
// You can also turn Terminal on or off between runs. A state may have both Exec
// and Terminal: true. Its jobs then stop there, and the next run with Terminal:
// false picks them up. Use this to hold back a step, such as sending reviews,
// until everything before it looks right.
//
// # Starting more jobs from a job
//
// Return a [KickRequest] for each new job, for example one per page of a listing.
// Don't call AddJob from an Exec; it panics during a run.
//
// A new job's ID is its parent's ID, "->" and its position in the list, counted
// from 0 each time. If the same job returns kicks a second time, the new jobs
// replace the earlier ones with the same IDs. So let a job kick from only one of
// its states, and don't return kicks along with a retry.
//
// After a crash, a parent whose step was not saved runs that step again and kicks
// the same IDs again. Jobs it had already started may then run a second time.
//
// # Results
//
// Keep results in the job context and read them from Run.Jobs after Exec returns,
// as the program above does. They are saved with the job, so there is no second
// file to keep in step with the run. Writing results to a file from an Exec
// function needs locking, and leaves duplicates if the step runs twice.
//
// Some steps must change something outside the program, such as sending an email
// or creating a review. If the program stops after the change is made but before
// the job is saved, that step runs again on resume. Check whether it was already
// done, or make sure that doing it twice is harmless.
//
// # Stopping
//
// Cancel the context to stop early, for example with [os/signal.NotifyContext].
// Exec waits for the Exec functions that are running and then returns the
// context's error. Their results are not saved, so those steps run again on
// resume. Pass ctx to slow calls so that they end quickly.
//
// Call [JsonSerializer.Close] after Exec has returned, never while it is running.
// It writes the whole run to the state file.
//
// If the program crashes or is killed, the next start continues from the last
// saved updates, and steps that were in progress run again. A crash very early in
// a new run can leave no state file, and then the next start is a new run. A
// power cut can lose the most recent updates.
//
// Use [NilSerializer] for runs that you don't need to resume.
//
// # Progress and logging
//
// A [StatusListener] is told how many jobs are waiting, running and completed in
// each state, whenever those numbers change because a job moved to another state.
// Use it to draw progress bars. Jobs are not handed out while StatusUpdate runs,
// so keep it fast. [NilStatusListener] does nothing.
//
// jorb logs with log/slog, several lines per job at Info level. Call
// slog.SetLogLoggerLevel(slog.LevelWarn) to hide them. That works as long as you
// have not replaced slog's default logger.
//
// # When not to use jorb
//
// jorb runs in one process and keeps the whole run in memory. If work must be
// spread across machines, survive the loss of the machine, or be sent in by other
// services, use a durable queue or workflow system such as River, Asynq or
// Temporal.
package jorb
