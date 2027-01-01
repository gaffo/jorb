// Command simplejob is a small but complete jorb program: 3 jobs each list a
// category of a shop, and kick a new job for every item in it. Those jobs fetch
// the item's price from an API that sometimes says to slow down.
//
//	go run ./examples/simplejob
//
// It prints how many jobs are in each state as it goes. Stop it with Ctrl-C and
// run it again, and it goes on where it was. To start over, run:
//
//	rm -rf simplejob.state.*
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"math/rand"
	"sort"
	"time"

	"github.com/gaffo/jorb"
)

const stateFile = "simplejob.state.json"

// The states a job can be in, besides jorb.TRIGGER_STATE_NEW, where the category jobs start.
const (
	stateListed            = "listed"              // a category that has kicked a job for each of its items
	stateFetch             = "fetch"               // an item that needs its price
	stateDone              = "done"                // an item that has its price
	stateFetchUnknownError = "fetch-unknown-error" // an item that failed for a reason the program doesn't know
)

// App holds what the jobs share, like API clients. It is not saved.
type App struct {
	Shop fakeShop
}

// Overall holds settings for the whole run. It is saved with the run.
type Overall struct {
	Currency string
}

// Job is the data of one job. Category jobs only use Category, item jobs use all of it.
type Job struct {
	Category string
	Item     string
	Price    string
}

func main() {
	// jorb logs several lines per job at Info level. Only show warnings and errors.
	slog.SetLogLoggerLevel(slog.LevelWarn)

	// The first Ctrl-C cancels ctx, which makes Exec return.
	ctx, stop := jorb.ContextWithSignals(context.Background())
	defer stop()

	states := []jorb.State[App, Overall, Job]{
		{
			TriggerState: jorb.TRIGGER_STATE_NEW,
			Exec:         listCategory,
			Concurrency:  1,
		},
		{
			TriggerState: stateFetch,
			Exec:         fetchPrice,
			// A call takes about 0.2 seconds, so 10 jobs at the same time can make up to 50 calls per second.
			Concurrency: 10,
			// Start at 20 calls per second, and stay between 1 and 50.
			RateLimit: jorb.NewAIMDRateLimiter(20, 1, 50),
		},
		// Jobs stop in a terminal state. The run is finished when every job is in one.
		{TriggerState: stateListed, Terminal: true},
		{TriggerState: stateDone, Terminal: true},
		{TriggerState: stateFetchUnknownError, Terminal: true},
	}

	serializer, run, err := jorb.NewJsonSerializer[Overall, Job](stateFile)
	if err != nil {
		log.Fatal(err)
	}

	// An empty run is a new one, so add its jobs. Otherwise this resumes a saved run, which has jobs already.
	if run.IsEmpty() {
		run.Name = "simplejob"
		run.Overall = Overall{Currency: "USD"}
		for _, category := range []string{"books", "games", "tools"} {
			run.AddJob(Job{Category: category})
		}
	}

	p, err := jorb.NewProcessor(App{}, states, serializer, printStatus{})
	if err != nil {
		log.Fatal(err)
	}

	// Exec returns when every job is in a terminal state, or early if ctx is canceled.
	execErr := p.Exec(ctx, run)

	// Write the whole run to the state file, now that Exec has returned.
	if err := serializer.Close(); err != nil {
		log.Fatal(err)
	}
	if execErr != nil {
		log.Fatal("stopped early, run again to resume: ", execErr)
	}
	printPrices(run)
}

// listCategory lists the items in a category and kicks a job for each one. The new jobs start in stateFetch. If the
// category's ID is 9a22538a, theirs are 9a22538a->0, 9a22538a->1 and so on.
func listCategory(ctx context.Context, app App, _ Overall, job Job) (Job, string, []jorb.KickRequest[Job], error) {
	var kicks []jorb.KickRequest[Job]
	for _, item := range app.Shop.List(job.Category) {
		kicks = append(kicks, jorb.KickRequest[Job]{
			C:     Job{Category: job.Category, Item: item},
			State: stateFetch,
		})
	}
	return job, stateListed, kicks, nil
}

// fetchPrice gets the price of one item.
func fetchPrice(ctx context.Context, app App, overall Overall, job Job) (Job, string, []jorb.KickRequest[Job], error) {
	price, err := app.Shop.Price(ctx, job.Item)

	// The API says to slow down. RateLimitError makes the limiter do that for all jobs in this state, and returning
	// the same state sends this job back to try again.
	if errors.Is(err, errTooManyRequests) {
		return job, stateFetch, nil, &jorb.RateLimitError{Err: err}
	}
	if err != nil {
		return job, stateFetchUnknownError, nil, err
	}

	job.Price = fmt.Sprintf("%d %s", price, overall.Currency)
	return job, stateDone, nil, nil
}

// printStatus is a jorb.StatusListener that prints a line with the job counts each time they change.
type printStatus struct{}

func (printStatus) StatusUpdate(status []jorb.StatusCount) {
	for _, s := range status {
		if s.Terminal {
			fmt.Printf("%s: %d  ", s.State, s.Completed)
		} else {
			fmt.Printf("%s: %d waiting, %d executing  ", s.State, s.Waiting, s.Executing)
		}
	}
	fmt.Println()
}

// printPrices prints the results, which are in the finished jobs.
func printPrices(run *jorb.Run[Overall, Job]) {
	var lines []string
	for _, job := range run.Jobs {
		if job.State == stateDone {
			lines = append(lines, job.C.Item+": "+job.C.Price)
		}
	}
	sort.Strings(lines)
	for _, line := range lines {
		fmt.Println(line)
	}
}

var errTooManyRequests = errors.New("429 too many requests")

// fakeShop stands in for a real API, so this runs offline. It has 10 items per category, and turns away 1 price
// call in 10.
type fakeShop struct{}

func (fakeShop) List(category string) []string {
	var items []string
	for i := 0; i < 10; i++ {
		items = append(items, fmt.Sprintf("%s-%d", category, i))
	}
	return items
}

func (fakeShop) Price(ctx context.Context, item string) (int, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-time.After(time.Duration(100+rand.Intn(200)) * time.Millisecond):
	}
	if rand.Float64() < 0.1 {
		return 0, errTooManyRequests
	}
	return 5 + rand.Intn(50), nil
}
