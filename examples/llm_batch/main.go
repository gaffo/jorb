// Command llm_batch sends 1000 prompts to an LLM and collects the answers. It
// finds the API's rate limit by itself and saves its progress, so you can stop
// it with Ctrl-C and run it again to finish the rest.
//
//	go run ./examples/llm_batch
//
// It writes the answers to llm_batch.answers.json when it stops.
//
// Some prompts fail with an error the program doesn't know. Those jobs end in
// the state run-prompt-unknown-error. To run them again, change their state back
// to "new" in llm_batch.state.json with a text editor, sed or an AI, and start
// the program again. If the program crashed, was killed, or was stopped with a
// second Ctrl-C, run this first, so that the file has everything that was saved:
//
//	go run ./examples/llm_batch --recover
//
// To start over:
//
//	rm -rf llm_batch.state.*
//
// The model is a fake, so this runs offline. To use a real one, replace
// fakeModel with a client for your provider.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"math/rand"
	"os"
	"sort"
	"time"

	"github.com/gaffo/jorb"
	"golang.org/x/time/rate"
)

const (
	stateFile   = "llm_batch.state.json"
	answersFile = "llm_batch.answers.json"
)

// Every job starts in jorb.TRIGGER_STATE_NEW and ends in one of these. The ones for errors are named after
// the work the job was doing and what went wrong in it.
const (
	stateDone                  = "done"
	stateRunPromptTimeout      = "run-prompt-timeout"
	stateRunPromptUnknownError = "run-prompt-unknown-error"
)

// Model is the LLM client.
type Model interface {
	// RunPrompt returns the model's answer. If it fails, retryable says whether the same prompt can work
	// later, which is the case when the API's rate limit was hit.
	RunPrompt(ctx context.Context, systemPrompt, prompt string) (answer string, retryable bool, err error)
}

// App holds the clients the jobs share. It is not saved.
type App struct {
	Model Model
}

// Overall holds settings for the whole run. It is saved with the run.
type Overall struct {
	SystemPrompt string
}

// Job holds one prompt and its answer. It is saved each time its Exec finishes.
type Job struct {
	ID     int
	Prompt string
	Answer string
}

func main() {
	recoverOnly := flag.Bool("recover", false, "bring the state file up to date after a crash or a kill, then exit")
	flag.Parse()

	// jorb logs several lines per job at Info level. Only show warnings and errors.
	slog.SetLogLoggerLevel(slog.LevelWarn)

	// The first Ctrl-C cancels ctx, which makes Exec return. A second one ends the program at once,
	// without closing the serializer.
	ctx, stop := jorb.ContextWithSignals(context.Background())
	defer stop()

	states := []jorb.State[App, Overall, Job]{
		{
			// The jobs this entry is for: the ones whose state is "new", which is where every job starts.
			TriggerState: jorb.TRIGGER_STATE_NEW,
			// The function that does the work. It is called once per job, and again each time it sends the
			// job back to this state.
			Exec: runPrompt,
			// How many jobs in this state can run at the same time. You need about the calls per second times
			// the seconds per call, plus some room. Here that is 60 x 0.05 = 3. A real model takes seconds per
			// call, so it needs many more.
			Concurrency: 10,
			// How many calls per second all those jobs make together. This limiter starts at 20 and finds
			// the API's real limit from there, but stays between 1 and 200. It climbs by 5% a second instead
			// of the usual 2%, because this API doesn't block programs that hit its limit often. A real one may do
			// that, so remove IncreaseFactor if you use one. If it has a quota per minute, a BackoffFactor of 0.5
			// gets fewer calls rejected.
			RateLimit: jorb.NewAIMDRateLimiterWithConfig(jorb.AIMDRateLimiterConfig{
				Initial: 20, Min: 1, Max: 200, IncreaseFactor: 1.05,
			}),
			// How long one call may take, and the state for jobs that take longer.
			Timeout: &jorb.Timeout{Duration: time.Minute, FailState: stateRunPromptTimeout},
		},
		// A terminal state is where a job stops. It needs no Exec, because its jobs are not run any more, and
		// the run is finished once every job is in a terminal state.
		{TriggerState: stateDone, Terminal: true},
		// Errors should get their own terminal states, so you can see what went wrong and re-queue these jobs
		// later by editing the JSON file.
		{TriggerState: stateRunPromptTimeout, Terminal: true},
		{TriggerState: stateRunPromptUnknownError, Terminal: true},
	}

	// The serializer saves the run as it goes. The run it returns is the one saved in the state file, or an
	// empty one if there is no such file.
	serializer, run, err := jorb.NewJsonSerializer[Overall, Job](stateFile)
	if err != nil {
		log.Fatal(err)
	}

	// Loading the run also reads the updates that a crash left in the logs next to the state file. Close
	// writes everything to the state file, so after this it is safe to edit.
	if *recoverOnly {
		if err := serializer.Close(); err != nil {
			log.Fatal(err)
		}
		printCounts(run)
		return
	}

	// An empty run is a new one, so add its jobs. Otherwise this resumes a saved run, which has them already.
	if run.IsEmpty() {
		run.Name = "llm-batch"
		run.Overall = Overall{SystemPrompt: "Answer in one sentence."}
		for i := 0; i < 1000; i++ {
			run.AddJob(Job{ID: i, Prompt: fmt.Sprintf("What is %d squared?", i)})
		}
	}

	p, err := jorb.NewProcessor(App{Model: newFakeModel()}, states, serializer, &jorb.NilStatusListener{})
	if err != nil {
		log.Fatal(err)
	}

	// Exec returns when every job is in a terminal state, or early if ctx is canceled.
	execErr := p.Exec(ctx, run)

	// Write the whole run to the state file. Only do this once Exec has returned, never while it is running.
	if err := serializer.Close(); err != nil {
		log.Fatal(err)
	}

	// Every answer is in the run, so make the output file from that in one go, instead of having the jobs
	// write to it while they run.
	if err := writeAnswers(run); err != nil {
		log.Fatal(err)
	}
	printCounts(run)
	if execErr != nil {
		log.Fatal("stopped early, run again to resume: ", execErr)
	}
}

// runPrompt sends one job's prompt to the model, and picks the job's next state from how the call went.
// jorb records the returned error on the job, so you can find it in the state file.
func runPrompt(ctx context.Context, app App, overall Overall, job Job) (Job, string, []jorb.KickRequest[Job], error) {
	answer, retryable, err := app.Model.RunPrompt(ctx, overall.SystemPrompt, job.Prompt)

	// We hit the API's rate limit. RateLimitError makes the rate limiter slow down for all jobs, and
	// returning the same state sends this job back to try again.
	if err != nil && retryable {
		return job, jorb.TRIGGER_STATE_NEW, nil, &jorb.RateLimitError{Err: err}
	}

	// Best practice: stop a job that hits an error you don't know, in a terminal state made for that error.
	// You usually develop a jorb program while it is working through the jobs, and new errors are normal.
	// This way the other jobs keep going while you look into it. Once you have fixed the program, edit the
	// state file to move the jobs in this state back to "new".
	if err != nil {
		return job, stateRunPromptUnknownError, nil, err
	}

	job.Answer = answer
	return job, stateDone, nil, nil
}

// writeAnswers writes the finished jobs to answersFile in ID order, replacing any earlier version.
func writeAnswers(run *jorb.Run[Overall, Job]) error {
	type answer struct {
		ID     int
		Prompt string
		Answer string
	}
	answers := []answer{}
	for _, job := range run.Jobs {
		if job.State == stateDone {
			answers = append(answers, answer{job.C.ID, job.C.Prompt, job.C.Answer})
		}
	}
	sort.Slice(answers, func(i, j int) bool { return answers[i].ID < answers[j].ID })

	data, err := json.MarshalIndent(answers, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(answersFile, data, 0o644)
}

// printCounts prints how many jobs are in each state.
func printCounts(run *jorb.Run[Overall, Job]) {
	counts := map[string]int{}
	for _, job := range run.Jobs {
		counts[job.State]++
	}
	fmt.Println(counts)
}

// fakeModel acts like an LLM API that takes about 50ms per call, allows 60 calls per second, and fails 1 call
// in 200 for a reason the program doesn't know.
type fakeModel struct{ limit *rate.Limiter }

func newFakeModel() fakeModel { return fakeModel{limit: rate.NewLimiter(60, 10)} }

func (m fakeModel) RunPrompt(ctx context.Context, systemPrompt, prompt string) (answer string, retryable bool, err error) {
	if !m.limit.Allow() {
		return "", true, errors.New("429 too many requests")
	}
	select {
	case <-ctx.Done():
		return "", false, ctx.Err()
	case <-time.After(time.Duration(25+rand.Intn(50)) * time.Millisecond):
	}
	if rand.Float64() < 0.005 {
		return "", false, errors.New("the model returned something unexpected")
	}
	return "answer to: " + prompt, false, nil
}
