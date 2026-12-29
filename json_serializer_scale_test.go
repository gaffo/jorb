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
	Steps int
	Tags  map[string]int
	Pad   string
}

// stepStates runs each job through "work" until it has done the given number of steps.
func stepStates(steps int) []State[MyAppContext, MyOverallContext, scaleJC] {
	return []State[MyAppContext, MyOverallContext, scaleJC]{
		{TriggerState: "work", Concurrency: 16, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc scaleJC) (scaleJC, string, []KickRequest[scaleJC], error) {
			jc.Steps++
			jc.Tags["steps"]++
			if jc.Steps >= steps {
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

// The processor must stop the program when saving fails, and leave every update saved before that on disk. It does
// that with log.Fatalf, which ends the process, so it runs in a child process.
func TestProcessor_StopsWhenFullWriteFails(t *testing.T) {
	const jobs, steps = 100, 200
	if dir := os.Getenv(failingSaveEnv); dir != "" {
		path := filepath.Join(dir, "state.json")
		ws, run, err := NewJsonSerializer[MyOverallContext, scaleJC](path)
		require.NoError(t, err)
		seedScaleJobs(run, jobs)
		require.NoError(t, fullWrite(ws))
		require.NoError(t, os.Mkdir(path+".tmp", 0700)) // makes every later full write fail
		p, err := NewProcessor(MyAppContext{}, stepStates(steps), ws, &NilStatusListener{})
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
		saved += j.C.Steps
	}
	require.NotZero(t, saved, "the updates before the failure must be in the log")
}

// Queueing must cost the same however many jobs are already waiting. Copying the waiting list for each new job
// makes a 50,000-job run take minutes. This counts memory allocations instead of time, so a busy machine can't
// change the result.
func TestProcessor_QueueingDoesNotCopyWaitingJobs(t *testing.T) {
	p, err := NewProcessor(MyAppContext{}, stepStates(1), &NilSerializer[MyOverallContext, scaleJC]{}, &NilStatusListener{})
	require.NoError(t, err)
	p.init()
	n := 0
	allocs := testing.AllocsPerRun(50_000, func() {
		p.stateStorage.queueJob(Job[scaleJC]{State: "work", C: scaleJC{Steps: n}})
		n++
	})
	require.Zero(t, allocs, "average allocations per queued job")
	for i, j := range p.stateStorage.stateWaitingJobsMap["work"] {
		require.Equal(t, i, j.C.Steps, "jobs must wait in the order they were queued")
	}
}

// Runs many jobs through the real processor, then checks that what is on disk matches. The time is only logged,
// because it depends on how busy the machine is.
func TestProcessor_LargeRunReloads(t *testing.T) {
	const jobs, steps = 10_000, 5
	// jorb logs every step, and the workers would spend most of the time waiting for each other to log.
	defer slog.SetLogLoggerLevel(slog.SetLogLoggerLevel(slog.LevelError))
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, scaleJC](path)
	require.NoError(t, err)
	seedScaleJobs(run, jobs)
	p, err := NewProcessor(MyAppContext{}, stepStates(steps), ws, &NilStatusListener{})
	require.NoError(t, err)
	start := time.Now()
	require.NoError(t, p.Exec(context.Background(), run))
	elapsed := time.Since(start)
	t.Logf("%d jobs, %d updates in %v (%.0f/s)", jobs, jobs*steps, elapsed, float64(jobs*steps)/elapsed.Seconds())

	check := func(name, path string) {
		re, got, err := NewJsonSerializer[MyOverallContext, scaleJC](path)
		require.NoError(t, err, name)
		require.Len(t, got.Jobs, jobs, name)
		for id, j := range got.Jobs {
			if j.State != "done" || j.C.Steps != steps {
				t.Fatalf("%s: job %s is %q after %d steps", name, id, j.State, j.C.Steps)
			}
		}
		require.NoError(t, re.Close())
	}
	waitForFullWrite(ws) // copyDir needs files that are not being replaced
	check("without Close", filepath.Join(copyDir(t, dir), "state.json"))
	require.NoError(t, ws.Close())
	check("after Close", path)
}

// countingOC counts full writes: each one marshals the overall context once.
type countingOC struct{ fullWrites *atomic.Int64 }

func (c countingOC) MarshalJSON() ([]byte, error) {
	c.fullWrites.Add(1)
	return []byte("{}"), nil
}

// Updates must stay cheap however big the run is, while full writes run in the background.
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
				j.C.Steps++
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
