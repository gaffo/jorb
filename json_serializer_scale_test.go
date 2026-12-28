package jorb

import (
	"bufio"
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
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

func seedScaleJobs(run *Run[MyOverallContext, scaleJC], jobs int) {
	pad := strings.Repeat("x", 1000)
	for i := 0; i < jobs; i++ {
		run.UpdateJob(Job[scaleJC]{
			Id: strconv.Itoa(i), State: "work", StateErrors: map[string][]string{},
			C: scaleJC{Tags: map[string]int{}, Pad: pad},
		})
	}
}

// ackSerializer prints each update once JobUpdate has returned, so a parent process knows what was saved.
type ackSerializer struct {
	*JsonSerializer[MyOverallContext, scaleJC]
}

func (s ackSerializer) JobUpdate(job Job[scaleJC]) error {
	if err := s.JsonSerializer.JobUpdate(job); err != nil {
		return err
	}
	_, err := fmt.Printf("ack %s %d\n", job.Id, job.C.Steps)
	return err
}

// TestKillChild is the process that TestProcessor_SurvivesKill starts and kills.
func TestKillChild(t *testing.T) {
	path := os.Getenv("JORB_KILL_CHILD")
	if path == "" {
		t.Skip("only runs as a child of TestProcessor_SurvivesKill")
	}
	jobs, err := strconv.Atoi(os.Getenv("JORB_KILL_JOBS"))
	require.NoError(t, err)
	steps, err := strconv.Atoi(os.Getenv("JORB_KILL_STEPS"))
	require.NoError(t, err)

	ws, run, err := NewJsonSerializer[MyOverallContext, scaleJC](path)
	require.NoError(t, err)
	if len(run.Jobs) == 0 {
		seedScaleJobs(run, jobs)
	}
	p, err := NewProcessor(MyAppContext{}, stepStates(steps), ackSerializer{ws}, &NilStatusListener{})
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), run))
	require.NoError(t, ws.Close())
}

// Kills a process running the real processor again and again, resuming from its files each time. Every update
// it reported as saved must be there, and the run must still finish with no step lost or repeated.
func TestProcessor_SurvivesKill(t *testing.T) {
	jobs, steps, kills, maxAcks := 2000, 100, 20, 5000
	if testing.Short() {
		jobs, steps, kills, maxAcks = 500, 60, 6, 2000
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	rng := rand.New(rand.NewSource(1))
	saved := map[string]int{}
	total, midWrite := 0, 0

	// runChild kills the child after killAfter acks, or lets it finish if killAfter is 0.
	runChild := func(killAfter int) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestKillChild$")
		cmd.Env = append(os.Environ(), "JORB_KILL_CHILD="+path, fmt.Sprint("JORB_KILL_JOBS=", jobs), fmt.Sprint("JORB_KILL_STEPS=", steps))
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.StdoutPipe()
		require.NoError(t, err)
		require.NoError(t, cmd.Start())
		acks, other := 0, ""
		for sc := bufio.NewScanner(out); sc.Scan(); {
			f := strings.Fields(sc.Text())
			if len(f) != 3 || f[0] != "ack" {
				other += sc.Text() + "\n"
				continue
			}
			n, err := strconv.Atoi(f[2])
			require.NoError(t, err)
			saved[f[1]] = n
			if acks++; acks == killAfter {
				require.NoError(t, cmd.Process.Kill())
			}
		}
		err = cmd.Wait()
		if killAfter == 0 || acks < killAfter {
			require.NoError(t, err, "child failed: %s%s", other, stderr.String())
		}
		total += acks
	}

	for k := 0; k < kills; k++ {
		runChild(1 + rng.Intn(maxAcks))
		if sealed, _ := filepath.Glob(filepath.Join(dir, "*.sealed.*")); len(sealed) > 0 {
			midWrite++
		}
		if _, err := os.Stat(path); os.IsNotExist(err) {
			clear(saved) // killed before the first full checkpoint: the next start seeds again
			continue
		}

		// Look at a copy, so the next child does the real recovery.
		ws, run, err := NewJsonSerializer[MyOverallContext, scaleJC](filepath.Join(copyDir(t, dir), "state.json"))
		require.NoError(t, err, "kill %d", k)
		require.Len(t, run.Jobs, jobs, "kill %d", k)
		lost := 0
		for id, n := range saved {
			if run.Jobs[id].C.Steps < n {
				lost++
			}
		}
		require.Zero(t, lost, "kill %d: jobs that went back to before a saved update", k)
		require.NoError(t, ws.Close())
	}
	require.NotZero(t, midWrite, "no kill landed during a full checkpoint, so the test proved too little")

	runChild(0)
	_, run, err := NewJsonSerializer[MyOverallContext, scaleJC](path)
	require.NoError(t, err)
	require.Len(t, run.Jobs, jobs)
	for id, j := range run.Jobs {
		require.Equal(t, "done", j.State, id)
		require.Equal(t, steps, j.C.Steps, id)
		require.Equal(t, steps, j.C.Tags["steps"], id)
	}
	t.Logf("%d kills, %d during a full checkpoint, %d saved updates, none lost", kills, midWrite, total)
}

// Runs many jobs through the real processor, then checks that what is on disk matches.
func TestProcessor_LargeRunIsFastAndReloads(t *testing.T) {
	const jobs, steps = 50_000, 5
	const budget = 30 * time.Second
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
	require.Less(t, elapsed, budget, "%d jobs took too long: %v", jobs, elapsed)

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
	waitIdle(ws) // copyDir needs files that are not being replaced
	check("without Close", filepath.Join(copyDir(t, dir), "state.json"))
	require.NoError(t, ws.Close())
	check("after Close", path)
}

// Updates must stay cheap however big the run is, while full checkpoints run in the background.
func TestJsonSerializer_JobUpdateStaysFastAtScale(t *testing.T) {
	for _, jobs := range []int{1_000, 50_000} {
		t.Run(fmt.Sprintf("jobs=%d", jobs), func(t *testing.T) {
			const updates = 50_000
			const meanBudget = time.Millisecond
			ws, run, err := NewJsonSerializer[MyOverallContext, scaleJC](filepath.Join(t.TempDir(), "state.json"))
			require.NoError(t, err)
			seedScaleJobs(run, jobs)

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
			waitIdle(ws)
			fullWrites := ws.sealSeq
			require.NoError(t, ws.Close())

			first, mean := took[0], sum/updates
			sort.Slice(took, func(i, j int) bool { return took[i] < took[j] })
			t.Logf("%d updates, %d full checkpoints: mean %v, first %v, p99 %v, max %v",
				updates, fullWrites, mean, first, took[updates*99/100], took[updates-1])
			require.NotZero(t, fullWrites)
			require.Less(t, mean, meanBudget, "mean JobUpdate %v exceeds budget %v", mean, meanBudget)
		})
	}
}
