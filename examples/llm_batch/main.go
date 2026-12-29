// Command llm_batch sends 1000 prompts to an LLM and collects the answers. It
// slows down when the API returns 429, retries temporary errors, and saves its
// progress, so you can stop it with Ctrl-C and run it again to finish the rest.
//
//	go run ./examples/llm_batch
//
// It writes the answers to llm_batch.answers.json when it stops. To start a new
// run instead of resuming, delete the saved one:
//
//	find . -maxdepth 1 -name 'llm_batch.state.*' -delete
//
// The model is a fake, so this runs offline. To use a real one, replace
// fakeModel with a client for your provider, and return errRateLimited and
// errOverloaded for its 429 and 503 responses.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"math/rand"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	"github.com/gaffo/jorb"
	"golang.org/x/time/rate"
)

const (
	stateFile   = "llm_batch.state.json"
	answersFile = "llm_batch.answers.json"
	maxAttempts = 5
)

// Every job starts in jorb.TRIGGER_STATE_NEW and ends in one of these.
const (
	stateDone     = "done"
	stateFailed   = "failed"    // still a temporary error after maxAttempts tries
	stateError    = "error"     // an error that trying again won't fix, such as a rejected prompt
	stateTimedOut = "timed-out" // a call took too long
)

// Temporary errors: the same prompt can work a moment later.
var (
	errRateLimited = errors.New("429 too many requests")
	errOverloaded  = errors.New("503 overloaded")
)

// Model is the LLM client.
type Model interface {
	RunPrompt(ctx context.Context, systemPrompt, prompt string) (string, error)
}

// App holds the clients the jobs share. It is not saved.
type App struct {
	Model Model
}

// Overall holds settings for the whole run. It is saved with the run.
type Overall struct {
	SystemPrompt string
}

// Job holds one prompt, its answer, and how often it was tried. It is saved after every try.
type Job struct {
	ID       int
	Prompt   string
	Answer   string
	Attempts int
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
			Exec:         runPrompt,
			Concurrency:  32,
			// Start at 20 calls per second and find the API's real limit from there, between 1 and 200.
			RateLimit: jorb.NewAIMDRateLimiter(20, 1, 200),
			Timeout:   &jorb.Timeout{Duration: time.Minute, FailState: stateTimedOut},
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

	// Only a new run needs its jobs added. A saved run already has them, finished or not.
	if newRun {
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
	// Close the serializer after that, never while Exec is running.
	execErr := p.Exec(ctx, run)
	if err := serializer.Close(); err != nil {
		log.Fatal(err)
	}

	if err := writeAnswers(run); err != nil {
		log.Fatal(err)
	}
	printCounts(run)
	if execErr != nil {
		log.Fatal("stopped early, run again to resume: ", execErr)
	}
}

// runPrompt sends one job's prompt to the model, and picks the job's next state from how the call went.
//
// Every call counts as an attempt, including the ones the API turns away with a 429. jorb records each
// returned error on the job, so the state file shows what went wrong on every try.
func runPrompt(ctx context.Context, app App, overall Overall, job Job) (Job, string, []jorb.KickRequest[Job], error) {
	job.Attempts++
	answer, err := app.Model.RunPrompt(ctx, overall.SystemPrompt, job.Prompt)
	if err == nil {
		job.Answer = answer
		return job, stateDone, nil, nil
	}

	rateLimited := errors.Is(err, errRateLimited)
	if !rateLimited && !errors.Is(err, errOverloaded) {
		return job, stateError, nil, err
	}
	if rateLimited {
		// This error type tells the rate limiter to slow down the calls of all jobs.
		err = &jorb.RateLimitError{Err: err}
	}
	if job.Attempts >= maxAttempts {
		return job, stateFailed, nil, err
	}
	return job, jorb.TRIGGER_STATE_NEW, nil, err // back to the same state, to try again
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

// fakeModel acts like an LLM API that takes about 50ms per call, allows 60 calls per second, and is
// overloaded for 1 call in 100.
type fakeModel struct{ limit *rate.Limiter }

func newFakeModel() fakeModel { return fakeModel{limit: rate.NewLimiter(60, 10)} }

func (m fakeModel) RunPrompt(ctx context.Context, systemPrompt, prompt string) (string, error) {
	if !m.limit.Allow() {
		return "", errRateLimited
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(time.Duration(25+rand.Intn(50)) * time.Millisecond):
	}
	if rand.Float64() < 0.01 {
		return "", errOverloaded
	}
	return "answer to: " + prompt, nil
}
