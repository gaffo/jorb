// The short example that pkg.go.dev shows in jorb's documentation. Go only shows functions named Example... from a
// _test.go file in the package's own folder, so it can't be in examples/ with the complete programs. go test runs it and
// checks its output.

package jorb_test

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/gaffo/jorb"
)

const stateDone = "done"

type app struct{}
type overall struct{ Greeting string }
type job struct {
	Name    string
	Message string
}

// A workflow with two states: every job is greeted, then lands in a terminal state.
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
