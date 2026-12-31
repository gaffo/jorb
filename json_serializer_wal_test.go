// Tests for how JsonSerializer saves a run while it executes: the log, the full writes in the background, failed writes
// and Close.

package jorb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatedOC lets a test hold a full write halfway. A full write turns Overall into JSON, and when a gate is set, that
// closes entered and then waits for release.
type gatedOC struct{ gate *atomic.Pointer[gate] }

type gate struct{ entered, release chan struct{} }

func (g gatedOC) MarshalJSON() ([]byte, error) {
	if g.gate != nil {
		if cur := g.gate.Swap(nil); cur != nil {
			close(cur.entered)
			<-cur.release
		}
	}
	return []byte("{}"), nil
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// copyDir copies the files in dir to a new folder: what would be on disk if the program were killed now.
func copyDir(t *testing.T, dir string) string {
	t.Helper()
	out := t.TempDir()
	for _, name := range dirNames(t, dir) {
		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(out, name), data, 0600))
	}
	return out
}

func walJob(id string, n int) Job[MyJobContext] {
	return Job[MyJobContext]{Id: id, State: "s", C: MyJobContext{Count: n}, StateErrors: map[string][]string{}}
}

func checkpointJobs(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var r struct{ Jobs map[string]json.RawMessage }
	require.NoError(t, json.Unmarshal(data, &r))
	return len(r.Jobs)
}

// waitForFullWrite waits until no full write is running.
func waitForFullWrite[OC, JC any](ws *JsonSerializer[OC, JC]) {
	ws.fullWriteMu.Lock()
	defer ws.fullWriteMu.Unlock()
}

// fullWrite does one full write now and returns its error.
func fullWrite[OC, JC any](ws *JsonSerializer[OC, JC]) error {
	ws.fullWriteMu.Lock()
	defer ws.fullWriteMu.Unlock()
	return ws.fullWrite()
}

func logFiles(t *testing.T, dir string) []string {
	t.Helper()
	var logs []string
	for _, name := range dirNames(t, dir) {
		if strings.HasSuffix(name, ".jsonl") {
			logs = append(logs, name)
		}
	}
	return logs
}

func oldLogs(t *testing.T, dir string) []string {
	t.Helper()
	var old []string
	for _, name := range logFiles(t, dir) {
		if strings.Contains(name, ".sealed.") {
			old = append(old, name)
		}
	}
	return old
}

func TestJsonSerializer_JobUpdateWritesWholeRun(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cp := filepath.Join(dir, "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
	require.NoError(t, err)
	defer ws.Close()

	for i := 0; i < 100; i++ {
		run.UpdateJob(walJob(fmt.Sprint(i), i))
	}
	require.Empty(t, dirNames(t, dir), "adding jobs must not write")

	require.NoError(t, ws.JobUpdate(run.Jobs["0"]))
	waitForFullWrite(ws)
	require.Equal(t, 100, checkpointJobs(t, cp))
}

func TestJsonSerializer_KilledDuringFirstFullWriteStartsEmpty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cp := filepath.Join(dir, "state.json")
	ws, run, err := NewJsonSerializer[gatedOC, MyJobContext](cp)
	require.NoError(t, err)

	g := &gate{entered: make(chan struct{}), release: make(chan struct{})}
	var gates atomic.Pointer[gate]
	gates.Store(g)
	run.Overall = gatedOC{&gates}
	run.UpdateJob(walJob("idle", 0))
	j := walJob("busy", 1)
	run.UpdateJob(j)
	require.NoError(t, ws.JobUpdate(j))
	<-g.entered
	require.NoFileExists(t, cp)

	crashed := copyDir(t, dir)
	ws2, run2, err := NewJsonSerializer[gatedOC, MyJobContext](filepath.Join(crashed, "state.json"))
	require.NoError(t, err)
	require.Empty(t, run2.Jobs, "the log only has some of the jobs, so it must not be taken for the run")
	require.Empty(t, logFiles(t, crashed), "logs of a run that can't be resumed must be deleted")
	require.NoError(t, ws2.Close())

	close(g.release)
	require.NoError(t, ws.Close())
}

func TestJsonSerializer_UpdatesContinueDuringFullWriteAndSurviveCrash(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cp := filepath.Join(dir, "state.json")
	ws, run, err := NewJsonSerializer[gatedOC, MyJobContext](cp)
	require.NoError(t, err)

	var gates atomic.Pointer[gate]
	run.Overall = gatedOC{&gates}
	run.UpdateJob(walJob("idle", 0))
	update := func(n int) {
		j := walJob("busy", n)
		run.UpdateJob(j)
		assert.NoError(t, ws.JobUpdate(j))
	}
	update(1)
	waitForFullWrite(ws)

	g := &gate{entered: make(chan struct{}), release: make(chan struct{})}
	gates.Store(g)
	update(2)
	<-g.entered // a full write is running now, with Count 2

	done := make(chan struct{})
	go func() {
		defer close(done)
		for n := 3; n <= 50; n++ {
			update(n)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("updates waited for a full write")
	}
	require.Len(t, oldLogs(t, dir), 1, "only one full write may run at a time")

	crashed := copyDir(t, dir)
	ws2, run2, err := NewJsonSerializer[gatedOC, MyJobContext](filepath.Join(crashed, "state.json"))
	require.NoError(t, err)
	require.Equal(t, 50, run2.Jobs["busy"].C.Count, "every logged update must survive a crash during a full write")
	require.Contains(t, run2.Jobs, "idle")
	require.NoError(t, ws2.Close())

	// The first JobUpdate after that full write must start another one, with every change so far.
	close(g.release)
	waitForFullWrite(ws)
	update(51)
	waitForFullWrite(ws)
	data, err := os.ReadFile(cp)
	require.NoError(t, err)
	var r Run[gatedOC, MyJobContext]
	require.NoError(t, json.Unmarshal(data, &r))
	require.Equal(t, 51, r.Jobs["busy"].C.Count)
	require.Empty(t, oldLogs(t, dir))
	require.NoError(t, ws.Close())
}

func TestJsonSerializer_FailedFullWriteStopsSaving(t *testing.T) {
	t.Parallel()
	for _, savedBefore := range []bool{false, true} {
		t.Run(fmt.Sprint("savedBefore=", savedBefore), func(t *testing.T) {
			dir := t.TempDir()
			cp := filepath.Join(dir, "state.json")
			ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
			require.NoError(t, err)
			run.UpdateJob(walJob("a", 1))
			if savedBefore {
				require.NoError(t, ws.JobUpdate(run.Jobs["a"]))
				waitForFullWrite(ws)
			}

			// A folder in the way of the .tmp file makes the full write fail.
			require.NoError(t, os.Mkdir(cp+".tmp", 0700))
			run.UpdateJob(walJob("a", 2))
			require.NoError(t, ws.JobUpdate(run.Jobs["a"]), "this update is in the log")
			waitForFullWrite(ws)

			// Saving must stay stopped, even though a full write would work again now.
			require.NoError(t, os.Remove(cp+".tmp"))
			before := copyDir(t, dir)
			run.UpdateJob(walJob("a", 3))
			for name, err := range map[string]error{
				"JobUpdate":       ws.JobUpdate(run.Jobs["a"]),
				"JobUpdate again": ws.JobUpdate(run.Jobs["a"]),
				"Close":           ws.Close(),
				"Close again":     ws.Close(),
			} {
				require.ErrorContains(t, err, "write state file", name)
			}
			requireSameFiles(t, before, dir)
			require.Len(t, oldLogs(t, dir), 1, "the log must be kept")

			if savedBefore {
				_, run2, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
				require.NoError(t, err)
				require.Equal(t, 2, run2.Jobs["a"].C.Count)
			}
		})
	}
}

// Until the new state.json is in place, only the old log has the latest changes. If it were deleted before that and the
// program crashed, they would be lost.
func TestJsonSerializer_OldLogIsKeptUntilStateFileIsReplaced(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cp := filepath.Join(dir, "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
	require.NoError(t, err)
	run.UpdateJob(walJob("a", 1))
	require.NoError(t, ws.JobUpdate(run.Jobs["a"]))
	waitForFullWrite(ws)
	saved, err := os.ReadFile(cp)
	require.NoError(t, err)

	// With a folder in the place of state.json, the .tmp file can be written but not renamed.
	require.NoError(t, os.Remove(cp))
	require.NoError(t, os.Mkdir(cp, 0700))
	run.UpdateJob(walJob("a", 2))
	require.NoError(t, ws.JobUpdate(run.Jobs["a"]))
	waitForFullWrite(ws)
	require.FileExists(t, cp+".tmp", "the write must have got as far as the rename")
	require.Error(t, ws.Close())
	require.Len(t, oldLogs(t, dir), 1)

	// Once the previous state.json is back, the start gets the change from the old log.
	require.NoError(t, os.Remove(cp))
	require.NoError(t, os.WriteFile(cp, saved, 0600))
	_, run2, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
	require.NoError(t, err)
	require.Equal(t, 2, run2.Jobs["a"].C.Count)
}

// halfWriter writes half of what it gets and then fails, like a disk that fills up.
type halfWriter struct{ io.WriteCloser }

func (h halfWriter) Write(data []byte) (int, error) {
	n, err := h.WriteCloser.Write(data[:len(data)/2])
	return n, errors.Join(errors.New("disk full"), err)
}

// A disk that fills up can leave half a line in the log. Nothing may be saved after it, and the next start must return
// an error that names the line. Once someone deletes that line, the run must have everything saved before it.
func TestJsonSerializer_FailedLogWriteStopsSaving(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path, log := filepath.Join(dir, "state.json"), filepath.Join(dir, "state.incremental.jsonl")
	ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](path)
	require.NoError(t, err)
	update := func(count int) error {
		run.UpdateJob(walJob("a", count))
		return ws.JobUpdate(run.Jobs["a"])
	}
	require.NoError(t, update(1))
	waitForFullWrite(ws)
	ws.fullWriteMu.Lock() // no full write can start, so the next changes stay in this log
	require.NoError(t, update(2))
	whole, err := os.ReadFile(log)
	require.NoError(t, err)

	file := ws.currentLog
	ws.currentLog = halfWriter{file}
	require.ErrorContains(t, update(3), "write to log: disk full")
	before := copyDir(t, dir)
	ws.currentLog = file // writing would work again now, but saving must stay stopped
	require.ErrorContains(t, update(4), "write to log: disk full")
	ws.fullWriteMu.Unlock()
	require.ErrorContains(t, ws.Close(), "write to log: disk full")
	requireSameFiles(t, before, dir)

	_, _, err = NewJsonSerializer[MyOverallContext, MyJobContext](path)
	require.ErrorContains(t, err, log+": line 2")
	requireSameFiles(t, before, dir)
	require.NoError(t, os.WriteFile(log, whole, 0600))
	_, run, err = NewJsonSerializer[MyOverallContext, MyJobContext](path)
	require.NoError(t, err)
	require.Equal(t, 2, run.Jobs["a"].C.Count)
}

func TestJsonSerializer_WritesFailAfterClose(t *testing.T) {
	t.Parallel()
	ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(t.TempDir(), "state.json"))
	require.NoError(t, err)
	run.UpdateJob(walJob("a", 1))
	require.NoError(t, ws.Close())
	require.NoError(t, ws.Close())
	require.ErrorIs(t, ws.JobUpdate(run.Jobs["a"]), errSerializerClosed)
}

// A signal handler and a deferred call can both call Close. If one of them returned before the run is saved, the program
// could exit too early.
func TestJsonSerializer_SecondCloseWaitsForTheFirst(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint("fail=", fail), func(t *testing.T) {
			cp := filepath.Join(t.TempDir(), "state.json")
			ws, run, err := NewJsonSerializer[gatedOC, MyJobContext](cp)
			require.NoError(t, err)
			g := &gate{entered: make(chan struct{}), release: make(chan struct{})}
			var gates atomic.Pointer[gate]
			gates.Store(g)
			run.Overall = gatedOC{&gates}
			run.UpdateJob(walJob("a", 1))
			if fail {
				require.NoError(t, os.Mkdir(cp, 0700)) // makes the rename fail
			}

			results := make(chan error, 2)
			go func() { results <- ws.Close() }()
			<-g.entered // the first Close is halfway through writing
			go func() { results <- ws.Close() }()
			select {
			case <-results:
				t.Fatal("Close returned before the run was saved")
			case <-time.After(100 * time.Millisecond):
			}
			close(g.release)
			first, second := <-results, <-results
			require.Equal(t, first, second)
			if fail {
				require.Error(t, first)
				return
			}
			require.NoError(t, first)
			require.Equal(t, 1, checkpointJobs(t, cp))
		})
	}
}

// The path of a run can have characters like [ in it. filepath.Glob gives those a special meaning, so it would not find
// the old log, and the changes in it would be lost.
func TestJsonSerializer_FindsOldLogWhenPathHasPatternCharacters(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"run[1].json", "run[1]*?/state.json"} {
		t.Run(name, func(t *testing.T) {
			cp := filepath.Join(t.TempDir(), name)
			dir := filepath.Dir(cp)
			require.NoError(t, os.MkdirAll(dir, 0700))
			require.NoError(t, os.WriteFile(cp, []byte(`{"Name":"n","Jobs":{},"Overall":{}}`), 0600))
			require.NoError(t, os.WriteFile(strings.TrimSuffix(cp, ".json")+".incremental.sealed.000001.jsonl",
				[]byte(`{"v":1,"op":"job","job":{"Id":"a","State":"s","C":{"Count":1}}}`+"\n"), 0600))
			for i := 0; i < 2; i++ {
				ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
				require.NoError(t, err)
				require.Contains(t, run.Jobs, "a", "open %d", i+1)
				require.Empty(t, logFiles(t, dir))
				require.NoError(t, ws.Close())
			}
		})
	}
}

func requireSameFiles(t *testing.T, want, got string) {
	t.Helper()
	require.Equal(t, dirNames(t, want), dirNames(t, got))
	for _, name := range dirNames(t, want) {
		w, err := os.ReadFile(filepath.Join(want, name))
		require.NoError(t, err)
		g, err := os.ReadFile(filepath.Join(got, name))
		require.NoError(t, err)
		require.Equal(t, string(w), string(g), name)
	}
}

func TestJsonSerializer_CreatesMissingFolders(t *testing.T) {
	t.Parallel()
	cp := filepath.Join(t.TempDir(), "not", "there", "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
	require.NoError(t, err)
	run.UpdateJob(walJob("a", 1))
	require.NoError(t, ws.JobUpdate(run.Jobs["a"]))
	require.NoError(t, ws.Close())
	require.Equal(t, 1, checkpointJobs(t, cp))
}

// slowLog takes a while to save a job, and records which ones it has saved.
type slowLog struct {
	NilSerializer[MyOverallContext, MyJobContext]
	saved sync.Map
}

func (s *slowLog) JobUpdate(jobs ...Job[MyJobContext]) error {
	time.Sleep(10 * time.Millisecond)
	for _, job := range jobs {
		s.saved.Store(job.C.Name+"/"+job.State, true)
	}
	return nil
}

func TestProcessor_SavesJobBeforeItsNextExec(t *testing.T) {
	t.Parallel()
	log := &slowLog{}
	var early atomic.Int32
	requireSaved := func(name string) {
		if _, ok := log.saved.Load(name + "/second"); !ok {
			early.Add(1)
		}
	}
	states := []State[MyAppContext, MyOverallContext, MyJobContext]{
		{TriggerState: "first", Concurrency: 2, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc MyJobContext) (MyJobContext, string, []KickRequest[MyJobContext], error) {
			kick := KickRequest[MyJobContext]{C: MyJobContext{Name: jc.Name + "-child"}, State: "second"}
			return jc, "second", []KickRequest[MyJobContext]{kick}, nil
		}},
		{TriggerState: "second", Concurrency: 2, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc MyJobContext) (MyJobContext, string, []KickRequest[MyJobContext], error) {
			requireSaved(jc.Name)
			return jc, "done", nil, nil
		}},
		{TriggerState: "done", Terminal: true},
	}
	run := NewRun[MyOverallContext, MyJobContext]("order", MyOverallContext{})
	for i := 0; i < 5; i++ {
		run.addJobWithState(MyJobContext{Name: fmt.Sprint("job", i)}, "first")
	}
	p, err := NewProcessor(MyAppContext{}, states, log, &NilStatusListener{})
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), run))
	require.Zero(t, early.Load(), "an Exec started before the job was saved")
}

type mapJC struct{ M map[string]int }

// Exec may change a map in its job while a full write runs. If the full write read that map, Go would end the program.
func TestProcessor_ExecMayChangeMapsInPlace(t *testing.T) {
	t.Parallel()
	ws, run, err := NewJsonSerializer[MyOverallContext, mapJC](filepath.Join(t.TempDir(), "state.json"))
	require.NoError(t, err)
	for i := 0; i < 200; i++ {
		run.addJobWithState(mapJC{M: map[string]int{}}, "work")
	}
	states := []State[MyAppContext, MyOverallContext, mapJC]{
		{TriggerState: "work", Concurrency: 16, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc mapJC) (mapJC, string, []KickRequest[mapJC], error) {
			for i := 0; i < 50; i++ {
				jc.M[fmt.Sprint(i)]++
			}
			if jc.M["0"] == 5 {
				return jc, "done", nil, nil
			}
			return jc, "work", nil, nil
		}},
		{TriggerState: "done", Terminal: true},
	}
	p, err := NewProcessor(MyAppContext{}, states, ws, &NilStatusListener{})
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), run))
	require.NoError(t, ws.Close())
	for _, j := range run.Jobs {
		require.Equal(t, 5, j.C.M["49"], "changes made in place must be kept")
	}
}

// ownJSON has its own MarshalJSON, which reads a map.
type ownJSON struct{ M map[string]string }

func (o ownJSON) MarshalJSON() ([]byte, error) { return json.Marshal(map[string]any{"M": o.M}) }

type dirtyJC struct {
	Own    ownJSON
	Map    map[string]string
	Nested map[string][]string
	Slice  []string
	Ptr    *string
	Big    *big.Int // keeps its data in unexported fields
}

// If a full write saved a job while Exec is halfway through changing it, a crash would leave a job that is half old and
// half new. It must save the job as it was before that Exec started, and the changes only after Exec returned.
func TestProcessor_FullWriteHasNoDirtyReads(t *testing.T) {
	t.Parallel()
	cp := filepath.Join(t.TempDir(), "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, dirtyJC](cp)
	require.NoError(t, err)
	value := func(s string) dirtyJC {
		return dirtyJC{Own: ownJSON{map[string]string{"k": s}}, Map: map[string]string{"k": s}, Nested: map[string][]string{"k": {s}}, Slice: []string{s}, Ptr: &s, Big: big.NewInt(int64(len(s)))}
	}
	run.addJobWithState(value("clean"), "work")

	halfway, release := make(chan struct{}), make(chan struct{})
	states := []State[MyAppContext, MyOverallContext, dirtyJC]{
		{TriggerState: "work", Concurrency: 1, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc dirtyJC) (dirtyJC, string, []KickRequest[dirtyJC], error) {
			jc.Own.M["k"], jc.Map["k"], jc.Nested["k"][0], jc.Slice[0], *jc.Ptr = "dirty", "dirty", "dirty", "dirty", "dirty"
			jc.Big.Sub(jc.Big, big.NewInt(8))
			close(halfway)
			<-release
			return value("finished"), "done", nil, nil
		}},
		{TriggerState: "done", Terminal: true},
	}
	p, err := NewProcessor(MyAppContext{}, states, ws, &NilStatusListener{})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- p.Exec(context.Background(), run) }()

	saved := func() Job[dirtyJC] {
		data, err := os.ReadFile(cp)
		require.NoError(t, err)
		var r Run[MyOverallContext, dirtyJC]
		require.NoError(t, json.Unmarshal(data, &r))
		require.Len(t, r.Jobs, 1)
		for _, j := range r.Jobs {
			return j
		}
		panic("unreachable")
	}

	<-halfway
	writeErr := fullWrite(ws)
	during := saved()
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, writeErr)
	assert.Equal(t, "work", during.State)
	assert.Equal(t, value("clean"), during.C, "the full write saved changes from an Exec that had not finished")

	require.NoError(t, ws.Close())
	after := saved()
	assert.Equal(t, "done", after.State)
	assert.Equal(t, value("finished"), after.C)
}

// lockedMap has its own lock, which it also takes in MarshalJSON.
type lockedMap struct {
	mu sync.Mutex
	m  map[string]int
}

func (l *lockedMap) MarshalJSON() ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return json.Marshal(l.m)
}

func (l *lockedMap) UnmarshalJSON(data []byte) error { return json.Unmarshal(data, &l.m) }

type countsJC struct {
	Execs  int
	Counts *struct{ Map lockedMap } // the lock is inside a plain struct behind a pointer
}

// runCounts calls Exec the given number of times for each job. Each time, it adds 1 to all 100 counts.
func runCounts[OC any](t *testing.T, s Serializer[OC, countsJC], run *Run[OC, countsJC], times int) {
	t.Helper()
	p, err := NewProcessor(MyAppContext{}, []State[MyAppContext, OC, countsJC]{
		{TriggerState: "work", Concurrency: 8, Exec: func(_ context.Context, _ MyAppContext, _ OC, jc countsJC) (countsJC, string, []KickRequest[countsJC], error) {
			for i := 0; i < 100; i++ {
				jc.Counts.Map.mu.Lock()
				jc.Counts.Map.m[fmt.Sprint(i)]++
				jc.Counts.Map.mu.Unlock()
			}
			if jc.Execs++; jc.Execs == times {
				return jc, "done", nil, nil
			}
			return jc, "work", nil, nil
		}},
		{TriggerState: "done", Terminal: true},
	}, s, nil)
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), run))
}

func newCountsJC() countsJC {
	jc := countsJC{Counts: new(struct{ Map lockedMap })}
	jc.Counts.Map.m = map[string]int{}
	return jc
}

// Jobs that share data must be able to protect it with a lock. That must work while full writes run, and every job must
// be saved with the final counts, whether they share them or not.
func TestProcessor_SavesTypesThatLockThemselves(t *testing.T) {
	t.Parallel()
	const jobs, execs = 50, 20
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprint("shared=", shared), func(t *testing.T) {
			cp := filepath.Join(t.TempDir(), "state.json")
			ws, run, err := NewJsonSerializer[MyOverallContext, countsJC](cp)
			require.NoError(t, err)
			jc, want := newCountsJC(), execs
			for i := 0; i < jobs; i++ {
				if !shared {
					jc = newCountsJC()
				}
				run.addJobWithState(jc, "work")
			}
			if shared {
				want = jobs * execs
			}
			runCounts[MyOverallContext](t, ws, run, execs)
			require.NoError(t, ws.Close())

			_, saved, err := NewJsonSerializer[MyOverallContext, countsJC](cp)
			require.NoError(t, err)
			require.Len(t, saved.Jobs, jobs)
			for id, j := range saved.Jobs {
				require.Equal(t, want, j.C.Counts.Map.m["99"], id)
			}
		})
	}
}

// Turning jobs into JSON takes time and memory, and fails for some types. A run that isn't saved must not do it.
func TestProcessor_NilSerializerDoesNotEncodeJobs(t *testing.T) {
	t.Parallel()
	run := NewRun[MyOverallContext, countsJC]("nil", MyOverallContext{})
	jc := newCountsJC()
	for i := 0; i < 50; i++ {
		run.addJobWithState(jc, "work")
	}
	runCounts[MyOverallContext](t, nil, run, 20)
	require.Equal(t, 50*20, jc.Counts.Map.m["99"])
	require.Nil(t, run.encoded)
}

func TestProcessor_ExecFailsWhenJobCannotBeEncoded(t *testing.T) {
	t.Parallel()
	ws, run, err := NewJsonSerializer[MyOverallContext, any](filepath.Join(t.TempDir(), "state.json"))
	require.NoError(t, err)
	run.addJobWithState(func() {}, "work")
	states := []State[MyAppContext, MyOverallContext, any]{
		{TriggerState: "work", Concurrency: 1, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc any) (any, string, []KickRequest[any], error) {
			t.Error("Exec ran for a job that can't be saved")
			return nil, "done", nil, nil
		}},
		{TriggerState: "done", Terminal: true},
	}
	p, err := NewProcessor(MyAppContext{}, states, ws, nil)
	require.NoError(t, err)
	require.ErrorContains(t, p.Exec(context.Background(), run), "encode job")
}

type sharingJC struct {
	At     time.Time
	Any    any
	Counts map[string]int
	Hidden *int `json:"-"`
}

// A parent and its kicks can share data without a lock if only one Exec runs at a time. Saving one of them must not read
// that data while the Exec of another one changes it.
func TestProcessor_KicksMaySharePartsOfTheirContext(t *testing.T) {
	t.Parallel()
	cp := filepath.Join(t.TempDir(), "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, sharingJC](cp)
	require.NoError(t, err)
	now, hidden := time.Now(), 0
	run.addJobWithState(sharingJC{At: now, Any: map[string]any{"a": []any{1.0}}, Counts: map[string]int{}, Hidden: &hidden}, "parent")
	states := []State[MyAppContext, MyOverallContext, sharingJC]{
		{TriggerState: "parent", Concurrency: 1, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc sharingJC) (sharingJC, string, []KickRequest[sharingJC], error) {
			jc.Counts["n"] = 7
			return jc, "done", []KickRequest[sharingJC]{{C: jc, State: "kick"}, {C: jc, State: "kick"}}, nil
		}},
		{TriggerState: "kick", Concurrency: 1, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc sharingJC) (sharingJC, string, []KickRequest[sharingJC], error) {
			jc.Counts["n"]++
			*jc.Hidden++
			jc.Any.(map[string]any)["a"].([]any)[0] = 9.0
			return jc, "done", nil, nil
		}},
		{TriggerState: "done", Terminal: true},
	}
	p, err := NewProcessor(MyAppContext{}, states, ws, nil)
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), run))
	require.NoError(t, ws.Close())
	require.Equal(t, 2, hidden)

	_, saved, err := NewJsonSerializer[MyOverallContext, sharingJC](cp)
	require.NoError(t, err)
	require.Len(t, saved.Jobs, 3)
	for id, j := range saved.Jobs {
		require.True(t, now.Equal(j.C.At), id)
		require.Equal(t, 9, j.C.Counts["n"], id)
		require.Equal(t, map[string]any{"a": []any{9.0}}, j.C.Any, id)
	}
}
