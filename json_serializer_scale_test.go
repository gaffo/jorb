package jorb

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math/rand"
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

// ackSerializer prints each update once JobUpdate has returned, so a parent process knows what was saved.
type ackSerializer struct {
	*JsonSerializer[MyOverallContext, scaleJC]
}

func (s ackSerializer) JobUpdate(jobs ...Job[scaleJC]) error {
	if err := s.JsonSerializer.JobUpdate(jobs...); err != nil {
		return err
	}
	for _, job := range jobs {
		if _, err := fmt.Printf("ack %s %d\n", job.Id, job.C.Steps); err != nil {
			return err
		}
	}
	return nil
}

// TestKillChild is the process that the tests below start and kill.
func TestKillChild(t *testing.T) {
	path := os.Getenv("JORB_KILL_CHILD")
	if path == "" {
		t.Skip("only runs as a child of the tests in this file")
	}
	slog.SetLogLoggerLevel(slog.LevelError) // the parent reads what we print, and jorb logs every step
	jobs, err := strconv.Atoi(os.Getenv("JORB_KILL_JOBS"))
	require.NoError(t, err)
	steps, err := strconv.Atoi(os.Getenv("JORB_KILL_STEPS"))
	require.NoError(t, err)

	ws, run, err := NewJsonSerializer[MyOverallContext, scaleJC](path)
	require.NoError(t, err)
	if len(run.Jobs) == 0 {
		seedScaleJobs(run, jobs)
	}
	if os.Getenv("JORB_KILL_BREAK") != "" {
		// Save once, then put a folder in the way of the .tmp file so that every later full write fails.
		require.NoError(t, fullWrite(ws))
		require.NoError(t, os.Mkdir(path+".tmp", 0700))
	}
	p, err := NewProcessor(MyAppContext{}, stepStates(steps), ackSerializer{ws}, &NilStatusListener{})
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), run))
	require.NoError(t, ws.Close())
}

// killChild runs TestKillChild and calls onAck for each update it reports as saved. It kills the child after
// killAfter of them, or lets it run if killAfter is 0. It returns what else the child printed and how it exited.
func killChild(t *testing.T, path string, jobs, steps, killAfter int, onAck func(id string, steps int), env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestKillChild$")
	cmd.Env = append(os.Environ(), "JORB_KILL_CHILD="+path, fmt.Sprint("JORB_KILL_JOBS=", jobs), fmt.Sprint("JORB_KILL_STEPS=", steps))
	cmd.Env = append(cmd.Env, env...)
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
		onAck(f[1], n)
		if acks++; acks == killAfter {
			require.NoError(t, cmd.Process.Kill())
		}
	}
	err = cmd.Wait()
	if killAfter > 0 && acks >= killAfter {
		err = nil // it was killed, as asked
	}
	return other + stderr.String(), err
}

// removeTornLine deletes the last line of a log if a crash cut it short, as a person would have to before
// opening the run again. It fails the test if anything but an unfinished last line is wrong.
func removeTornLine(t *testing.T, dir string, openErr error) {
	t.Helper()
	logs, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	require.NoError(t, err)
	for _, path := range logs {
		if !strings.Contains(openErr.Error(), filepath.Base(path)) {
			continue
		}
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NotEqual(t, byte('\n'), data[len(data)-1], "a complete line is bad: %v", openErr)
		require.ErrorContains(t, openErr, fmt.Sprintf("line %d:", bytes.Count(data, []byte("\n"))+1))
		require.NoError(t, os.WriteFile(path, data[:bytes.LastIndexByte(data, '\n')+1], 0600))
		return
	}
	require.NoError(t, openErr)
}

// Kills a process running the real processor again and again, resuming from its files each time. Every update
// it reported as saved must be there, and the run must still finish with no step lost or repeated.
func TestProcessor_SurvivesKill(t *testing.T) {
	jobs, steps, kills, maxAcks := 1000, 50, 20, 2500
	if testing.Short() {
		jobs, steps, kills, maxAcks = 500, 60, 6, 2000
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	rng := rand.New(rand.NewSource(1))
	saved := map[string]int{}
	total, midWrite, torn := 0, 0, 0
	onAck := func(id string, n int) {
		saved[id] = n
		total++
	}

	for k := 0; k < kills; k++ {
		out, err := killChild(t, path, jobs, steps, 1+rng.Intn(maxAcks), onAck)
		require.NoError(t, err, "child failed: %s", out)
		if len(oldLogs(t, dir)) > 0 {
			midWrite++
		}
		if _, err := os.Stat(path); os.IsNotExist(err) {
			clear(saved) // killed before the first full write finished: the next start seeds again
			continue
		}

		// Look at a copy, so the next child does the real recovery.
		ws, run, err := NewJsonSerializer[MyOverallContext, scaleJC](filepath.Join(copyDir(t, dir), "state.json"))
		if err != nil {
			torn++
			removeTornLine(t, dir, err)
			ws, run, err = NewJsonSerializer[MyOverallContext, scaleJC](filepath.Join(copyDir(t, dir), "state.json"))
		}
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
	require.NotZero(t, midWrite, "no kill landed during a full write, so the test proved too little")

	out, err := killChild(t, path, jobs, steps, 0, onAck)
	require.NoError(t, err, "child failed: %s", out)
	_, run, err := NewJsonSerializer[MyOverallContext, scaleJC](path)
	require.NoError(t, err)
	require.Len(t, run.Jobs, jobs)
	for id, j := range run.Jobs {
		require.Equal(t, "done", j.State, id)
		require.Equal(t, steps, j.C.Steps, id)
		require.Equal(t, steps, j.C.Tags["steps"], id)
	}
	t.Logf("%d kills, %d during a full write, %d left a cut-off last line, %d saved updates, none lost", kills, midWrite, torn, total)
}

// The processor must stop the program when a full write fails, and leave every saved update on disk.
func TestProcessor_StopsWhenFullWriteFails(t *testing.T) {
	const jobs, steps = 500, 200
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	saved := map[string]int{}
	total := 0
	out, err := killChild(t, path, jobs, steps, 0, func(id string, n int) {
		saved[id] = n
		total++
	}, "JORB_KILL_BREAK=1")
	require.Error(t, err, "the program kept going")
	require.Contains(t, out, "Error serializing")
	require.Contains(t, out, "write state file")
	require.NotZero(t, total)
	require.Less(t, total, jobs*steps)

	require.NoError(t, os.Remove(path+".tmp"))
	_, run, err := NewJsonSerializer[MyOverallContext, scaleJC](path)
	require.NoError(t, err)
	require.Len(t, run.Jobs, jobs)
	for id, n := range saved {
		require.GreaterOrEqual(t, run.Jobs[id].C.Steps, n, id)
	}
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
