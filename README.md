# jorb: batch workflows with adaptive rate limiting and resume, on one machine

[![Go Reference](https://pkg.go.dev/badge/github.com/gaffo/jorb.svg)](https://pkg.go.dev/github.com/gaffo/jorb)

jorb is a Go library for running large batches of jobs through a state machine on a single machine. Each step gets its own concurrency limit, its own rate limit (fixed, or adaptive AIMD that backs off on HTTP 429), and an optional per-attempt timeout. Every job's state is checkpointed to disk, so you can Ctrl-C a run and start it again where it left off. There is no queue, broker, database, or cluster to run.

Typical uses:

- **Thousands of LLM API calls** (Claude, OpenAI, Gemini, a local model) that need to back off when the provider returns 429 or "overloaded", retry transient failures, and resume after a crash. See [`examples/llm_batch`](examples/llm_batch/main.go).
- **Crawls and API syncs** that fan out (one listing call spawns a job per page or item) against rate-limited services.
- **Fleet-wide code changes:** check out, edit, build, commit, open a review, then watch status, with a different rate limit on each step.

```sh
go get github.com/gaffo/jorb
```

## Quick start

This is [`examples/quickstart`](examples/quickstart/main.go), a complete program that calls a rate-limited API, retries, and resumes:

```go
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
```

See [Best practices](#best-practices) for why it is built this way. For a bigger example, run `go run ./examples/llm_batch` in a clone of this repo, stop it with Ctrl-C, and run it again to see it resume.

## When to use jorb, and when not

| You need | Use |
|---|---|
| A big batch on one box, per-step rate limits and concurrency, resume after a crash | **jorb** |
| A bounded group of goroutines with no persistence or rate limiting | `errgroup` or `sourcegraph/conc` |
| Background jobs enqueued by a web app, run by workers on several machines | A durable queue: River (Postgres or SQLite), Asynq (Redis) |
| Long-lived workflows that must survive the host dying, with history and signals | Temporal |
| A one-off script that calls one API a few hundred times | A loop and a `rate.Limiter` |

Every job's state must fit in memory and serialize to JSON. If the disk is lost, so is the run.

## Why "concentrated" computing

Jorb is a Concentrated (as opposed to Distributed) workflow system. Single computers are BIG and FAST these days. 
You can do a lot with them, but there aren't many nice workflow composition systems that don't require all sorts of distributed craziness 
like a message queue and multiple nodes and processes.

Jorb is that system for golang.

I use it when I have complex batch jobs that need:
- To not run in a massively complex distributed computing system
- Easy to debug and expand while in flight (who doesn't code in the debugger)
- Rate limiting per step (including adaptive AIMD rate limiting)
- Concurrency controls per step
- Fancy Status bars (I found that https://github.com/vbauerster/mpb makes a good status listener, not provided currently)
- Error recovery
- State checkpointing
- Very easy to stop and restart at whim

For instance I'm currently using it to power large sets of code changes, where I need to check out packages, make changes, commit, trial build on a fleet, monitor status,
fork state depending on build success or failure, cut cr, send cr via email/slack/etc, check status. Many of these steps have rate limits with services or sane rate limits with the
OS.

# More examples

- [`examples/llm_batch`](examples/llm_batch/main.go): 1000 LLM prompts with AIMD backoff, capped retries, timeouts and resume.
- [`examples/quickstart`](examples/quickstart/main.go): the program above.
- [`examples/aimd`](examples/aimd/main.go): adaptive rate limiting on its own.
- [`example_test.go`](example_test.go): small runnable examples (a basic workflow, fan-out with `KickRequest`, AIMD backoff), also shown on [pkg.go.dev](https://pkg.go.dev/github.com/gaffo/jorb#pkg-examples).
- The tests in [`processor_test.go`](processor_test.go) cover most edge cases.

# Features

## Adaptive Rate Limiting (AIMD)

Jorb includes built-in adaptive rate limiting using AIMD (Additive Increase, Multiplicative Decrease) backoff:

```go
states := []jorb.State[AC, OC, JC]{
    {
        TriggerState: jorb.TRIGGER_STATE_NEW,
        Exec:         makeAPICall,
        Concurrency:  10,
        RateLimit:    jorb.NewAIMDRateLimiter(100, 10, 200), // start, min, max req/s
    },
}
```

Return `&jorb.RateLimitError{Err: err}` from your exec function when rate limits are hit, and the processor will automatically back off and recover:

```go
func makeAPICall(ctx context.Context, ac AC, oc OC, jc JC) (JC, string, []jorb.KickRequest[JC], error) {
    _, err := api.Call()
    if isRateLimited(err) {
        return jc, jorb.TRIGGER_STATE_NEW, nil, &jorb.RateLimitError{Err: err}
    }
    return jc, "done", nil, nil
}
```

Use an [`AIMDRateLimiter`](ratelimit.go) as `RateLimit` so backoff applies. A plain `*rate.Limiter` still works for fixed limits, but returning [`RateLimitError`](ratelimit.go) without an [`BackoffRateLimiter`](ratelimit.go) only records the error (see `slog.Debug` in the processor).

Tune AIMD with [`NewAIMDRateLimiterWithConfig`](ratelimit.go) and [`AIMDRateLimiterConfig`](ratelimit.go). Additive increase is **at most one +1 per `IncreaseInterval`** (default 1s) since the last applied increase. Pass a [`Clock`](ratelimit.go) to control time in tests. Concurrent multiplicative backoffs are **coalesced** by default; set **`DisableBackoffMerge`** so every `Backoff()` applies a full ×0.5.

The rate limiter automatically:
- Backs off on rate-limit errors (×0.5 per effective backoff step, clamped to min)
- Increases on success (+1 per increase interval while under max)
- Stays within configured min/max bounds (initial/min/max are normalized, including `min > max` and non-positive inputs)

## Per-State Timeout

Set `State.Timeout` to bound how long a single `Exec` invocation may run. When the deadline expires the worker routes the job to a configured `FailState` and records a `"timed out after <duration>"` entry in the job's `StateErrors`. The timeout applies per attempt, so a state that re-enqueues itself for retry receives a fresh window each time:

```go
states := []jorb.State[AC, OC, JC]{
    {
        TriggerState: jorb.TRIGGER_STATE_NEW,
        Exec:         fetch,
        Concurrency:  10,
        Timeout: &jorb.Timeout{
            Duration:  30 * time.Second,
            FailState: "fetch-failed",
        },
    },
    {TriggerState: "fetch-failed", Terminal: true},
    {TriggerState: "done", Terminal: true},
}
```

A nil `Timeout` (the default) disables the deadline. `NewProcessor` rejects misconfigured timeouts at construction: zero/negative `Duration`, missing `FailState`, or a `FailState` that is not in the registered state set. A `Timeout` on a terminal state is allowed and has no effect, so you can flip a state's `Terminal` flag without removing its timeout.

Outer cancellation of the context passed to `Processor.Exec` (for example, a Ctrl-C of the host process) is **not** reclassified as a timeout. The worker only routes to `FailState` when its own deadline elapses and the parent context is still healthy; otherwise the original error propagates so callers can distinguish operator-driven shutdown from a stuck job.

# Concepts

When making a program you basically need the following: AC, OC, JC, Job, Run, States, StatusListener, persistence (`JsonSerializer` or `NilSerializer`), and a Processor

## AC: Application Context
This is a struct where you can pass job specific application context to the jobs as they execute state transitions.
Generaly I put implementations or funcs that let me call apis, like aws sdk clients.

This is usually epmemeral per go process run, don't keep state here, just glue your app into this

This is passed into each state exec function invocation

## OC: Overalll Context
This is the overall state for your job, store state (generally immutable) here for values that all of your jobs in a Run will need. 
I'll store things like a database name, or file name or work directory that is specific to that run.

This is passed into each state exec function invocation

## JC: Job Context
This is a per-job state that is specific to this workflow. Go wide table format here, using a union of all of the fields that all of this workflow's states
will need.

This is passed into each state exec function invocation. You mutate it locally and return the updated JC.

*NOTE*: These fields need to be JSON serialzable.

## Job
A job has a State (string) and a JC which contains your workflow specific state for each job. Jobs also track their state transitions, parent jobs, and errors per state.

## Run
A run is a serializable group of jobs. Generally you create a run and add jobs to it then fire it at a processor. Or you load a previous job with a serialzier, fire it
at a processor. It's meant to be super restartable.

You can also load up a run and spit outreports once it's been fully processed (or reallly at any time). It contains ALL of the state for a job other than the AC.

## States
A State is a description of a possible state that a job can be in, a state has:

* A TriggerState which is a string matching the state of the jobs you want this state to process
* An optional ExecFunction which does the acutal processing (more in a sec)
* Terminal: if the state is terminal, then it won't process, and a run will be considered complete when all jobs are in terminal states. Fun note, you can just swap in code on if a state
is terminal to patch up workflows or to stop certain actions (I turn terminal off in off hours so I don't send actual CRs, just all the pre-validation). flag.Bool works great for this.
* Concurrency: the number of concurrent procesors for this state, this is nice if the steps take a while esp on network calls
* RateLimit: a rate.Limit that is shared by all processors for this state, great if you are hitting a rate limited api
* Timeout: an optional `*Timeout` that bounds how long a single Exec invocation may run; on expiry the job routes to the configured FailState (see [Per-State Timeout](#per-state-timeout))

Typically you want to be pretty granular with your steps. For instance in a recent workflow I have seperate states for:
* File modification
* Git Add
* Git Commit
* Git Push
* Git Fetch
* Git rev-parse
This really just helps with debugging and "redriving" where you need to quickly send all of a state back to another state to patch them up, esp when developing flows and
handling errors.

### ExecFunc
This is the meat of the work. The general contract is that it is called with:
* AC - execution (app) context
* OC - overall context
* JC - app specific context

And returns: 
* JC - updated with the state mutations that state did
* NewState - the next state you want to go to with this job. It's totaly fine to go to the same state or previous states. On errors I usually come back to the same state which is basically a retry, or go to a seperate terminal state for specific errors (this is good because it allows you to easily redrive by editing the state file with find and replace).
* optional []KickRequests - these are requests to span new jobs. This is how you fork a workflow. For instance if you get data from a table and you want to fire a lot of S3 fetches, use this.
it's fine if you take the job that kicked everythign else and send it to a termainal state and do all the other work, or just re-use it as the first of many. Kicks will get a job ID that is ${parent_id}->${new_seq}.
* error - This is logged on the job by state and will eventually have logic for retries and termination if there are too many

# Best practices

[`examples/llm_batch`](examples/llm_batch/main.go) is built this way. The [package documentation](https://pkg.go.dev/github.com/gaffo/jorb) explains them in more detail.

## Put data in the right context
* **AC:** clients and other things the jobs share. It is never saved, and many execs use it at once, so it must be safe for that.
* **OC:** settings for the whole run. It is saved, and a resumed run gets the saved one. Don't change it while the run executes.
* **JC:** one job's input, progress and results, as plain JSON data in exported fields. Change your copy and return it.

## Name your states, and keep them small
* Always make `jorb.TRIGGER_STATE_NEW` (`"new"`) your first state, and add jobs with `run.AddJob`, which starts them there.
* Prefer `AddJob` over `AddJobWithState`, which puts a job straight into a later state. That is mostly useful in tests, to try one step without running the ones before it.
* Make the other state names constants. A job sent to a state that doesn't exist crashes the program.
* Do one small step per state, like the git steps [above](#states). The state then tells you exactly where a job failed, and you can run that step again without repeating the ones before it.

## Use the state file to decide between new and resume
Check whether the state file exists before you call `NewJsonSerializer`. If it's missing, add your jobs. If it's there, you get the saved run with all its jobs, so don't add them again. To start over, delete the state file and the files next to it that share its name (`quickstart.state.*`).

## Give every kind of error a place to go
* **Temporary errors** (429, 503): return the same state to retry. Count every try in the JC, and move the job to a terminal state like `failed` after a few. jorb doesn't cap retries, and doesn't wait between them unless the state has a `RateLimit`.
* **Anything else**, including errors you don't recognize: go straight to a separate terminal state like `error`. Don't loop on it.
* **Rate limits:** wrap the error in `jorb.RateLimitError` so an `AIMDRateLimiter` slows down.
* **Slow calls:** set a `Timeout` with its own `FailState`, pass `ctx` to the call and return its error. An exec that ignores `ctx` is not interrupted.

Every error you return is kept in the job's `StateErrors`, under the state that returned it. The error alone doesn't move the job; the state you return does. The exception is a timeout, which goes to the `FailState`.

## Re-run failures by editing the state file
Find and replace the state of the jobs you want to run again:

```sh
sed -i.bak 's/"State":"failed"/"State":"new"/g' quickstart.state.json
```

* Only do this after the program exited cleanly. After a crash or a kill there can be a log of updates next to the state file, and the next start applies it over your edit. Run the program and stop it with Ctrl-C first.
* The job keeps its count of tries. Reset that too if it should get all of them again.
* To hold back a step, give its state both an `Exec` and `Terminal: true`. Jobs stop there until you run with `Terminal: false`.

## Kick from one state only
Return a `KickRequest` for each job you want to start. `AddJob` panics during a run.

* Kicked jobs are numbered from 0 every time a job returns kicks, so kicking twice from the same job replaces the first set. Kick from one state, and not along with a retry.
* After a crash the parent may kick the same jobs again, so they can run twice.

## Read results from the run at the end
Keep results in the JC and write your report from `run.Jobs` after `Exec` returns. Don't write a side file from an exec: it needs locking, and you get duplicates if the step runs twice.

If a step has to change something outside, like sending an email or opening a CR, it can happen twice after a crash or a Ctrl-C. Check whether it was already done, or make sure twice is harmless.

## Stop cleanly
Cancel the context on Ctrl-C with `signal.NotifyContext`, let `Exec` return, then call `Close()`. Never call `Close()` while `Exec` is running. Steps that were still running are not saved and run again when you resume.

## Quiet the logs
jorb logs several lines per job at Info level. `slog.SetLogLoggerLevel(slog.LevelWarn)` hides them, unless you replaced slog's default logger.

# StatusListener
You can use a nil one but I hook this up to a hash of progress bars per state to show my status.

You have to have one cause I'm too lazy to deal with nil.

# Persistence (JsonSerializer)
Use `NewJsonSerializer` with a checkpoint file path and `JsonSerializerConfig{}`, pass the returned `*JsonSerializer` and `*Run` into `NewProcessor`, and call `Close()` on shutdown so the final checkpoint is written and incremental JSONL files are merged away. That gives incremental JSONL appends on each completion plus periodic full checkpoints.

If you do not need disk persistence, use `NilSerializer` as the persistence argument (no-op append/checkpoint).

# Processor
This does all the work: construct it with an app context and states, then `Exec` a run. It blocks until processing finishes, invoking exec functions, JSON persistence, and the status listener as needed.

# Other Notes
This is super alpha software. I am point releasing it every breaking change at the v0.0.x level. 

There are several places where I just log.Fatal if the app is in an invalid state especially if a unknown state string is found. The nice thing
is the app tries to checkpoint the run file state every job completion, so you usually lose little information.

State saving: about that, work is definitely queueing up before it gets serialized. I need to optimize this better with batching so I'm not doing as many expensive saves.

Throughput: speaking of throughput, there's definitely room for improvement here.  Too much work is getting queued up for the processors. 
Too much work is stacking up on the return queue.

Metrics: I'd really like to get metrics around how long states are taking, how many are executing on average, and where the bottle necks are. I think that many of the
states can be dynamically adjusted on concurrency for optimal performance (when you do memory or disk or cpu heavy jobs).

It uses slog, but doesn't setup a default logger, you can fix this by creating a file logger. It's VERY spammy if you don't. 

Testing and refactoring is needed. It's getting better but testing a system like this is complex, and I need to pull some of the major functions into their own functions so I can test a lot of the edge cases
without firing up a big job.
