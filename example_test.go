package jorb_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"sort"
	"strings"

	"github.com/gaffo/jorb"
)

// quietLogs silences jorb's per-job logging so only the example's own output
// shows. Call the returned func to restore the previous loggers.
func quietLogs() func() {
	prevLog, prevSlog := log.Writer(), slog.Default()
	log.SetOutput(io.Discard)
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	return func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevLog)
	}
}

type app struct{}
type overall struct{ Greeting string }
type job struct {
	Name    string
	Message string
}

// A two-step workflow: every job is greeted, then lands in a terminal state.
// NilSerializer keeps the run in memory; use NewJsonSerializer to resume after a restart.
func ExampleProcessor() {
	defer quietLogs()()

	states := []jorb.State[app, overall, job]{
		{
			TriggerState: jorb.TRIGGER_STATE_NEW,
			Concurrency:  4,
			Exec: func(ctx context.Context, _ app, oc overall, jc job) (job, string, []jorb.KickRequest[job], error) {
				jc.Message = oc.Greeting + ", " + jc.Name
				return jc, "done", nil, nil
			},
		},
		{TriggerState: "done", Terminal: true},
	}

	run := jorb.NewRun[overall, job]("greetings", overall{Greeting: "hello"})
	for _, name := range []string{"ada", "grace", "linus"} {
		run.AddJob(job{Name: name})
	}

	p, err := jorb.NewProcessor(app{}, states, &jorb.NilSerializer[overall, job]{}, &jorb.NilStatusListener{})
	if err != nil {
		panic(err)
	}
	if err := p.Exec(context.Background(), run); err != nil {
		panic(err)
	}

	var out []string
	for _, j := range run.Jobs {
		out = append(out, j.State+": "+j.C.Message)
	}
	sort.Strings(out)
	fmt.Println(strings.Join(out, "\n"))
	// Output:
	// done: hello, ada
	// done: hello, grace
	// done: hello, linus
}

// Fan-out: a job returns KickRequests to spawn child jobs, here one per page
// of a listing. Children get IDs of the form "<parent id>-><n>", with n counted
// from 0 on every return, so a job should return kicks from only one step.
func ExampleKickRequest() {
	defer quietLogs()()

	states := []jorb.State[app, overall, job]{
		{
			TriggerState: "list",
			Concurrency:  1,
			Exec: func(ctx context.Context, _ app, _ overall, jc job) (job, string, []jorb.KickRequest[job], error) {
				var kicks []jorb.KickRequest[job]
				for _, page := range []string{"page-1", "page-2", "page-3"} {
					kicks = append(kicks, jorb.KickRequest[job]{C: job{Name: page}, State: "fetch"})
				}
				return jc, "listed", kicks, nil
			},
		},
		{
			TriggerState: "fetch",
			Concurrency:  8,
			Exec: func(ctx context.Context, _ app, _ overall, jc job) (job, string, []jorb.KickRequest[job], error) {
				jc.Message = "fetched " + jc.Name
				return jc, "done", nil, nil
			},
		},
		{TriggerState: "listed", Terminal: true},
		{TriggerState: "done", Terminal: true},
	}

	run := jorb.NewRun[overall, job]("crawl", overall{})
	run.AddJobWithState(job{Name: "index"}, "list")

	p, err := jorb.NewProcessor(app{}, states, &jorb.NilSerializer[overall, job]{}, &jorb.NilStatusListener{})
	if err != nil {
		panic(err)
	}
	if err := p.Exec(context.Background(), run); err != nil {
		panic(err)
	}

	var out []string
	for _, j := range run.Jobs {
		if j.State == "done" {
			out = append(out, j.C.Message)
		}
	}
	sort.Strings(out)
	fmt.Println(len(run.Jobs), "jobs")
	fmt.Println(strings.Join(out, "\n"))
	// Output:
	// 4 jobs
	// fetched page-1
	// fetched page-2
	// fetched page-3
}

// Adaptive rate limiting for a flaky API: return a RateLimitError when the
// service answers 429 and send the job back to the same state to retry. The
// AIMD limiter lowers its rate on backoff and climbs back while calls succeed.
func ExampleAIMDRateLimiter() {
	defer quietLogs()()

	errTooMany := errors.New("429 too many requests")
	calls := map[string]int{}

	states := []jorb.State[app, overall, job]{
		{
			TriggerState: "call",
			Concurrency:  1,
			RateLimit:    jorb.NewAIMDRateLimiter(50, 1, 100), // start, min, max requests per second
			Exec: func(ctx context.Context, _ app, _ overall, jc job) (job, string, []jorb.KickRequest[job], error) {
				calls[jc.Name]++
				if calls[jc.Name] == 1 { // the first attempt for each job is throttled
					return jc, "call", nil, &jorb.RateLimitError{Err: errTooMany}
				}
				jc.Message = fmt.Sprintf("ok after %d attempts", calls[jc.Name])
				return jc, "done", nil, nil
			},
		},
		{TriggerState: "done", Terminal: true},
	}

	run := jorb.NewRun[overall, job]("api", overall{})
	run.AddJobWithState(job{Name: "a"}, "call")
	run.AddJobWithState(job{Name: "b"}, "call")

	p, err := jorb.NewProcessor(app{}, states, &jorb.NilSerializer[overall, job]{}, &jorb.NilStatusListener{})
	if err != nil {
		panic(err)
	}
	if err := p.Exec(context.Background(), run); err != nil {
		panic(err)
	}

	var out []string
	for _, j := range run.Jobs {
		out = append(out, fmt.Sprintf("%s %s: %s (errors: %v)", j.C.Name, j.State, j.C.Message, j.StateErrors["call"]))
	}
	sort.Strings(out)
	fmt.Println(strings.Join(out, "\n"))
	// Output:
	// a done: ok after 2 attempts (errors: [rate limit exceeded: 429 too many requests])
	// b done: ok after 2 attempts (errors: [rate limit exceeded: 429 too many requests])
}
