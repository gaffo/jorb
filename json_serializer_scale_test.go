package jorb

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type scaleJC struct {
	Execs int
	Tags  map[string]int
	Pad   string
}

// repeatStates calls Exec for each job until it has run the given number of times, and then moves the job to "done".
func repeatStates(times int) []State[MyAppContext, MyOverallContext, scaleJC] {
	return []State[MyAppContext, MyOverallContext, scaleJC]{
		{TriggerState: "work", Concurrency: 16, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc scaleJC) (scaleJC, string, []KickRequest[scaleJC], error) {
			jc.Execs++
			jc.Tags["execs"]++
			if jc.Execs >= times {
				return jc, "done", nil, nil
			}
			return jc, "work", nil, nil
		}},
		{TriggerState: "done", Terminal: true},
	}
}

func seedScaleJobs[OC any](run *Run[OC, scaleJC], jobs int) {
	pad := strings.Repeat("x", 1000)
	for i := 0; i < jobs; i++ {
		run.UpdateJob(Job[scaleJC]{
			Id: strconv.Itoa(i), State: "work", StateErrors: map[string][]string{},
			C: scaleJC{Tags: map[string]int{}, Pad: pad},
		})
	}
}

const failingSaveEnv = "JORB_FAILING_SAVE_DIR"

// If the processor went on after saving failed, everything it did from then on would be lost. It must end the program
// instead, and what was saved before must still be on disk. It ends the program with log.Fatalf, so this test runs it in
// a child process.
func TestProcessor_StopsWhenFullWriteFails(t *testing.T) {
	const jobs, execs = 100, 200
	if dir := os.Getenv(failingSaveEnv); dir != "" {
		path := filepath.Join(dir, "state.json")
		ws, run, err := NewJsonSerializer[MyOverallContext, scaleJC](path)
		require.NoError(t, err)
		seedScaleJobs(run, jobs)
		require.NoError(t, fullWrite(ws))
		require.NoError(t, os.Mkdir(path+".tmp", 0700)) // makes every later full write fail
		p, err := NewProcessor(MyAppContext{}, repeatStates(execs), ws, &NilStatusListener{})
		require.NoError(t, err)
		_ = p.Exec(context.Background(), run)
		fmt.Println("the processor went on")
		return
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestProcessor_StopsWhenFullWriteFails$")
	cmd.Env = append(os.Environ(), failingSaveEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(out), "write state file")
	require.NotContains(t, string(out), "the processor went on")

	require.NoError(t, os.Remove(filepath.Join(dir, "state.json.tmp")))
	_, run, err := NewJsonSerializer[MyOverallContext, scaleJC](filepath.Join(dir, "state.json"))
	require.NoError(t, err)
	require.Len(t, run.Jobs, jobs)
	saved := 0
	for _, j := range run.Jobs {
		saved += j.C.Execs
	}
	require.NotZero(t, saved, "what was saved before the failure must be in the log")
}

// If the list of waiting jobs were copied for each new job, a run with 50,000 jobs would take minutes. This counts
// memory allocations and not time, so that a busy machine can't make it fail.
func TestProcessor_QueueingDoesNotCopyWaitingJobs(t *testing.T) {
	p, err := NewProcessor(MyAppContext{}, repeatStates(1), &NilSerializer[MyOverallContext, scaleJC]{}, &NilStatusListener{})
	require.NoError(t, err)
	p.init()
	n := 0
	allocs := testing.AllocsPerRun(50_000, func() {
		p.stateStorage.queueJob(Job[scaleJC]{State: "work", C: scaleJC{Execs: n}})
		n++
	})
	require.Zero(t, allocs, "average allocations per queued job")
	for i, j := range p.stateStorage.stateWaitingJobsMap["work"] {
		require.Equal(t, i, j.C.Execs, "jobs must wait in the order they were queued")
	}
}

// Runs 10,000 jobs and checks that all of them are on disk as they ended, before and after Close. The time is only
// logged, because it depends on how busy the machine is.
func TestProcessor_LargeRunReloads(t *testing.T) {
	const jobs, execs = 10_000, 5
	// jorb writes several slog lines for every Exec, and the workers would mostly wait for each other to write them.
	defer slog.SetLogLoggerLevel(slog.SetLogLoggerLevel(slog.LevelError))
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, scaleJC](path)
	require.NoError(t, err)
	seedScaleJobs(run, jobs)
	p, err := NewProcessor(MyAppContext{}, repeatStates(execs), ws, &NilStatusListener{})
	require.NoError(t, err)
	start := time.Now()
	require.NoError(t, p.Exec(context.Background(), run))
	elapsed := time.Since(start)
	t.Logf("%d jobs, %d updates in %v (%.0f/s)", jobs, jobs*execs, elapsed, float64(jobs*execs)/elapsed.Seconds())

	check := func(name, path string) {
		re, got, err := NewJsonSerializer[MyOverallContext, scaleJC](path)
		require.NoError(t, err, name)
		require.Len(t, got.Jobs, jobs, name)
		for id, j := range got.Jobs {
			if j.State != "done" || j.C.Execs != execs {
				t.Fatalf("%s: job %s is %q after %d Execs", name, id, j.State, j.C.Execs)
			}
		}
		require.NoError(t, re.Close())
	}
	waitForFullWrite(ws) // it replaces files, and copyDir could miss one
	check("without Close", filepath.Join(copyDir(t, dir), "state.json"))
	require.NoError(t, ws.Close())
	check("after Close", path)
}

// countingOC counts full writes: Overall is turned into JSON once in each.
type countingOC struct{ fullWrites *atomic.Int64 }

func (c countingOC) MarshalJSON() ([]byte, error) {
	c.fullWrites.Add(1)
	return []byte("{}"), nil
}

// If JobUpdate waited for full writes, it would take longer the more jobs the run has.
func TestJsonSerializer_JobUpdateStaysFastAtScale(t *testing.T) {
	for _, jobs := range []int{1_000, 20_000} {
		t.Run(fmt.Sprintf("jobs=%d", jobs), func(t *testing.T) {
			const updates = 20_000
			const meanBudget = 5 * time.Millisecond
			ws, run, err := NewJsonSerializer[countingOC, scaleJC](filepath.Join(t.TempDir(), "state.json"))
			require.NoError(t, err)
			var fullWrites atomic.Int64
			run.Overall = countingOC{&fullWrites}
			seedScaleJobs(run, jobs)
			require.NoError(t, run.startRunning()) // as Exec does

			took := make([]time.Duration, updates)
			var sum time.Duration
			for i := range took {
				j := run.Jobs[strconv.Itoa(i%jobs)]
				j.C.Execs++
				run.UpdateJob(j)
				start := time.Now()
				require.NoError(t, ws.JobUpdate(j))
				took[i] = time.Since(start)
				sum += took[i]
			}
			waitForFullWrite(ws)
			count := fullWrites.Load()
			require.NoError(t, ws.Close())

			first, mean := took[0], sum/updates
			sort.Slice(took, func(i, j int) bool { return took[i] < took[j] })
			t.Logf("%d updates, %d full writes: mean %v, first %v, p99 %v, max %v",
				updates, count, mean, first, took[updates*99/100], took[updates-1])
			require.NotZero(t, count)
			require.Less(t, mean, meanBudget, "mean JobUpdate %v exceeds budget %v", mean, meanBudget)
		})
	}
}
