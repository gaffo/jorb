// Command llm_batch runs a large batch of LLM prompts on one machine with jorb:
// adaptive rate limiting that backs off on HTTP 429, bounded concurrency, a
// per-attempt timeout, bounded retries, and a checkpoint so you can Ctrl-C and
// rerun to resume where it stopped.
//
// It ships with a fake model that throttles randomly so it runs offline. Swap
// fakeModel for a client of your provider's SDK (Anthropic, OpenAI, Gemini, a
// local server) and map its 429 / "overloaded" errors to errRateLimited.
//
//	go run ./examples/llm_batch            # first run: 1000 prompts
//	go run ./examples/llm_batch            # rerun: resumes, finishes the rest
//	rm -r llm_batch.state.json* answers.jsonl   # start over
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/rand"
	"os"
	"time"

	"github.com/gaffo/jorb"
	"golang.org/x/time/rate"
)

const maxAttempts = 5

// Model is the one call the workflow needs. Put your real client behind it.
type Model interface {
	Complete(ctx context.Context, prompt string) (string, error)
}

var errRateLimited = errors.New("429 too many requests")

// App holds things that are not persisted: clients and open files.
type App struct {
	Model Model
	Out   *json.Encoder
}

// Overall is shared, persisted run configuration.
type Overall struct {
	SystemPrompt string
}

// Job is one prompt's persisted state. Fields must be JSON-serializable.
type Job struct {
	ID       int
	Prompt   string
	Answer   string
	Attempts int
	LastErr  string
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil))) // jorb logs every job at Info

	out, err := os.OpenFile("answers.jsonl", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		log.Fatal(err)
	}
	defer out.Close()

	states := []jorb.State[App, Overall, Job]{
		{
			TriggerState: "complete",
			Exec:         complete,
			Concurrency:  32, // in-flight requests
			// Start at 20 req/s, never below 1, never above 200. Halves on
			// each RateLimitError, then climbs by 1 req/s each second.
			RateLimit: jorb.NewAIMDRateLimiter(20, 1, 200),
			Timeout:   &jorb.Timeout{Duration: 60 * time.Second, FailState: "timed-out"},
		},
		{
			TriggerState: "write",
			Exec:         write,
			Concurrency:  1, // a single writer, so answers.jsonl needs no lock
		},
		{TriggerState: "written", Terminal: true},
		{TriggerState: "failed", Terminal: true},
		// To retry timeouts, rerun with this state non-terminal, or edit
		// "timed-out" to "complete" in the checkpoint file.
		{TriggerState: "timed-out", Terminal: true},
	}

	store, run, err := jorb.NewJsonSerializer[Overall, Job]("llm_batch.state.json")
	if err != nil {
		log.Fatal(err)
	}
	defer store.Close()

	if len(run.Jobs) == 0 { // fresh start; otherwise resume what is on disk
		run.Name = "llm-batch"
		run.Overall = Overall{SystemPrompt: "Answer in one sentence."}
		for i := 0; i < 1000; i++ {
			run.AddJobWithState(Job{ID: i, Prompt: fmt.Sprintf("What is %d squared?", i)}, "complete")
		}
		// Write the seeded jobs to disk now. Otherwise jobs that have not run yet
		// exist only in memory until the first periodic checkpoint.
		if err := store.CheckpointSync(); err != nil {
			log.Fatal(err)
		}
	}

	app := App{Model: newFakeModel(), Out: json.NewEncoder(out)}
	p, err := jorb.NewProcessor(app, states, store, &progress{})
	if err != nil {
		log.Fatal(err)
	}
	if err := p.Exec(context.Background(), run); err != nil {
		log.Fatal(err)
	}
	fmt.Println()
}

func complete(ctx context.Context, app App, oc Overall, jc Job) (Job, string, []jorb.KickRequest[Job], error) {
	jc.Attempts++
	answer, err := app.Model.Complete(ctx, oc.SystemPrompt+"\n\n"+jc.Prompt)
	switch {
	case errors.Is(err, errRateLimited):
		// Back off the shared limiter and retry. Throttling does not use up an attempt.
		jc.Attempts--
		return jc, "complete", nil, &jorb.RateLimitError{Err: err}
	case err != nil && jc.Attempts >= maxAttempts:
		jc.LastErr = err.Error()
		return jc, "failed", nil, err
	case err != nil:
		return jc, "complete", nil, err // retry
	}
	jc.Answer = answer
	return jc, "write", nil, nil
}

// write is at-least-once: if the process dies after writing but before the
// job's "written" state is persisted, the answer is written again on resume.
// Dedupe answers.jsonl by id if that matters.
func write(ctx context.Context, app App, _ Overall, jc Job) (Job, string, []jorb.KickRequest[Job], error) {
	if err := app.Out.Encode(map[string]any{"id": jc.ID, "prompt": jc.Prompt, "answer": jc.Answer}); err != nil {
		return jc, "write", nil, err
	}
	return jc, "written", nil, nil
}

// progress prints one line per status update.
type progress struct{}

func (progress) StatusUpdate(counts []jorb.StatusCount) {
	line := "\r"
	for _, c := range counts {
		line += fmt.Sprintf("%s=%d ", c.State, c.Completed+c.Executing+c.Waiting)
	}
	fmt.Print(line)
}

// fakeModel stands in for a real LLM API: ~50ms latency, a server-side
// capacity of 60 requests/s (calls over it get 429, as with a real provider),
// and 1% transient failures.
type fakeModel struct{ capacity *rate.Limiter }

func newFakeModel() fakeModel { return fakeModel{capacity: rate.NewLimiter(60, 10)} }

func (m fakeModel) Complete(ctx context.Context, prompt string) (string, error) {
	if !m.capacity.Allow() {
		return "", errRateLimited
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(time.Duration(25+rand.Intn(50)) * time.Millisecond):
	}
	if rand.Float64() < 0.01 {
		return "", errors.New("503 upstream error")
	}
	return "answer to: " + prompt[len(prompt)-20:], nil
}
