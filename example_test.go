package jorb_test

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/gaffo/jorb"
)

// States used by the examples, besides jorb.TRIGGER_STATE_NEW.
const (
	stateFetch  = "fetch"
	stateListed = "listed"
	stateDone   = "done"
	stateFailed = "failed"
)

type app struct{}
type overall struct{ Greeting string }
type job struct {
	Name     string
	Message  string
	Attempts int
}

// A two-step workflow: every job is greeted, then lands in a terminal state.
// NilSerializer keeps the run in memory; use NewJsonSerializer to resume after a restart.
func ExampleProcessor() {
	states := []jorb.State[app, overall, job]{
		{
			TriggerState: jorb.TRIGGER_STATE_NEW,
			Concurrency:  4,
			Exec: func(ctx context.Context, _ app, oc overall, jc job) (job, string, []jorb.KickRequest[job], error) {
				jc.Message = oc.Greeting + ", " + jc.Name
				return jc, stateDone, nil, nil
			},
		},
		{TriggerState: stateDone, Terminal: true},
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
	states := []jorb.State[app, overall, job]{
		{
			TriggerState: jorb.TRIGGER_STATE_NEW,
			Concurrency:  1,
			Exec: func(ctx context.Context, _ app, _ overall, jc job) (job, string, []jorb.KickRequest[job], error) {
				var kicks []jorb.KickRequest[job]
				for _, page := range []string{"page-1", "page-2", "page-3"} {
					kicks = append(kicks, jorb.KickRequest[job]{C: job{Name: page}, State: stateFetch})
				}
				return jc, stateListed, kicks, nil
			},
		},
		{
			TriggerState: stateFetch,
			Concurrency:  8,
			Exec: func(ctx context.Context, _ app, _ overall, jc job) (job, string, []jorb.KickRequest[job], error) {
				jc.Message = "fetched " + jc.Name
				return jc, stateDone, nil, nil
			},
		},
		{TriggerState: stateListed, Terminal: true},
		{TriggerState: stateDone, Terminal: true},
	}

	run := jorb.NewRun[overall, job]("crawl", overall{})
	run.AddJob(job{Name: "index"})

	p, err := jorb.NewProcessor(app{}, states, &jorb.NilSerializer[overall, job]{}, &jorb.NilStatusListener{})
	if err != nil {
		panic(err)
	}
	if err := p.Exec(context.Background(), run); err != nil {
		panic(err)
	}

	var out []string
	for _, j := range run.Jobs {
		if j.State == stateDone {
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
	const maxAttempts = 5
	// callAPI stands in for an API that turns away each job's first call.
	callAPI := func(attempt int) error {
		if attempt == 1 {
			return errors.New("429 too many requests")
		}
		return nil
	}

	states := []jorb.State[app, overall, job]{
		{
			TriggerState: jorb.TRIGGER_STATE_NEW,
			Concurrency:  1,
			RateLimit:    jorb.NewAIMDRateLimiter(50, 1, 100), // start, min, max requests per second
			Exec: func(ctx context.Context, _ app, _ overall, jc job) (job, string, []jorb.KickRequest[job], error) {
				jc.Attempts++
				err := callAPI(jc.Attempts)
				switch {
				case err == nil:
					jc.Message = fmt.Sprintf("ok after %d attempts", jc.Attempts)
					return jc, stateDone, nil, nil
				case jc.Attempts >= maxAttempts:
					return jc, stateFailed, nil, &jorb.RateLimitError{Err: err}
				default:
					return jc, jorb.TRIGGER_STATE_NEW, nil, &jorb.RateLimitError{Err: err}
				}
			},
		},
		{TriggerState: stateDone, Terminal: true},
		{TriggerState: stateFailed, Terminal: true},
	}

	run := jorb.NewRun[overall, job]("api", overall{})
	run.AddJob(job{Name: "a"})
	run.AddJob(job{Name: "b"})

	p, err := jorb.NewProcessor(app{}, states, &jorb.NilSerializer[overall, job]{}, &jorb.NilStatusListener{})
	if err != nil {
		panic(err)
	}
	if err := p.Exec(context.Background(), run); err != nil {
		panic(err)
	}

	var out []string
	for _, j := range run.Jobs {
		out = append(out, fmt.Sprintf("%s %s: %s (errors: %v)", j.C.Name, j.State, j.C.Message, j.StateErrors[jorb.TRIGGER_STATE_NEW]))
	}
	sort.Strings(out)
	fmt.Println(strings.Join(out, "\n"))
	// Output:
	// a done: ok after 2 attempts (errors: [rate limit exceeded: 429 too many requests])
	// b done: ok after 2 attempts (errors: [rate limit exceeded: 429 too many requests])
}
