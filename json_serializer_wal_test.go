package jorb

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatedJC blocks while being marshaled whenever a gate is set, which freezes a full checkpoint midway.
type gatedJC struct {
	N    int
	gate *atomic.Pointer[gate]
}

type gate struct{ entered, release chan struct{} }

func (g gatedJC) MarshalJSON() ([]byte, error) {
	if g.gate != nil {
		if cur := g.gate.Swap(nil); cur != nil {
			close(cur.entered)
			<-cur.release
		}
	}
	return []byte(fmt.Sprintf(`{"N":%d}`, g.N)), nil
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

// copyDir captures what a crash at this moment would leave behind.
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

func TestJsonSerializer_FirstUpdateWritesWholeRun(t *testing.T) {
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
	waitIdle(ws)
	require.Equal(t, 100, checkpointJobs(t, cp))
}

func waitIdle[OC, JC any](ws *JsonSerializer[OC, JC]) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.waitIdleLocked()
}

func TestJsonSerializer_FirstUpdateDoesNotWaitForCheckpoint(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cp := filepath.Join(dir, "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, gatedJC](cp)
	require.NoError(t, err)

	g := &gate{entered: make(chan struct{}), release: make(chan struct{})}
	var gates atomic.Pointer[gate]
	gates.Store(g)
	run.UpdateJob(Job[gatedJC]{Id: "idle", State: "s", C: gatedJC{gate: &gates}})

	done := make(chan struct{})
	go func() {
		defer close(done)
		for n := 1; n <= 20; n++ {
			j := Job[gatedJC]{Id: "busy", State: "s", C: gatedJC{N: n}}
			run.UpdateJob(j)
			assert.NoError(t, ws.JobUpdate(j))
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the first update waited for its checkpoint")
	}
	<-g.entered
	require.NoFileExists(t, cp)

	// Killed before the first checkpoint finishes: no file, so the caller seeds again.
	ws2, run2, err := NewJsonSerializer[MyOverallContext, gatedJC](filepath.Join(copyDir(t, dir), "state.json"))
	require.NoError(t, err)
	require.Empty(t, run2.Jobs)
	require.NoError(t, ws2.Close())

	// Killed just after it finishes: everything is there.
	close(g.release)
	waitIdle(ws)
	ws3, run3, err := NewJsonSerializer[MyOverallContext, gatedJC](filepath.Join(copyDir(t, dir), "state.json"))
	require.NoError(t, err)
	require.Len(t, run3.Jobs, 2)
	require.Equal(t, 20, run3.Jobs["busy"].C.N)
	require.NoError(t, ws3.Close())
	require.NoError(t, ws.Close())
}

func TestJsonSerializer_FailedFirstCheckpointIsReported(t *testing.T) {
	t.Parallel()
	cp := filepath.Join(t.TempDir(), "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(cp+".tmp", 0700)) // makes the full checkpoint fail
	run.UpdateJob(walJob("a", 1))
	require.NoError(t, ws.JobUpdate(run.Jobs["a"]))
	waitIdle(ws)
	require.ErrorContains(t, ws.JobUpdate(run.Jobs["a"]), "first checkpoint")

	require.NoError(t, os.Remove(cp+".tmp"))
	require.NoError(t, ws.CheckpointSync())
	require.NoError(t, ws.JobUpdate(run.Jobs["a"]), "a later successful checkpoint clears the error")
	require.NoError(t, ws.Close())
}

func TestJsonSerializer_UpdatesContinueDuringCheckpointAndSurviveCrash(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cp := filepath.Join(dir, "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, gatedJC](cp)
	require.NoError(t, err)

	// The gate is on a job that is never updated, so only a full checkpoint marshals it.
	var gates atomic.Pointer[gate]
	run.UpdateJob(Job[gatedJC]{Id: "idle", State: "s", C: gatedJC{gate: &gates}})
	update := func(n int) {
		j := Job[gatedJC]{Id: "busy", State: "s", C: gatedJC{N: n}}
		run.UpdateJob(j)
		require.NoError(t, ws.JobUpdate(j))
	}
	update(1)
	require.NoError(t, ws.CheckpointSync())

	g := &gate{entered: make(chan struct{}), release: make(chan struct{})}
	gates.Store(g)
	update(2)
	<-g.entered // the background checkpoint now holds a copy with N=2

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
		t.Fatal("updates blocked while a checkpoint was being written")
	}

	sealed, err := filepath.Glob(filepath.Join(dir, "*.sealed.*"))
	require.NoError(t, err)
	require.Len(t, sealed, 1, "only one checkpoint may be in progress")

	crashed := copyDir(t, dir)
	ws2, run2, err := NewJsonSerializer[MyOverallContext, gatedJC](filepath.Join(crashed, "state.json"))
	require.NoError(t, err)
	require.Equal(t, 50, run2.Jobs["busy"].C.N, "every logged update must survive a crash mid-checkpoint")
	require.Contains(t, run2.Jobs, "idle")
	require.NoError(t, ws2.Close())

	// The first update after the checkpoint finishes starts the next one, covering everything so far.
	close(g.release)
	waitIdle(ws)
	update(51)
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(cp)
		if err != nil {
			return false
		}
		var r Run[MyOverallContext, gatedJC]
		left, _ := filepath.Glob(filepath.Join(dir, "*.sealed.*"))
		return json.Unmarshal(data, &r) == nil && r.Jobs["busy"].C.N == 51 && len(left) == 0
	}, 10*time.Second, 5*time.Millisecond)
	require.NoError(t, ws.Close())
}

func TestJsonSerializer_FailedCheckpointKeepsLogsAndRetries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cp := filepath.Join(dir, "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
	require.NoError(t, err)
	defer ws.Close()
	run.UpdateJob(walJob("a", 1))
	require.NoError(t, ws.CheckpointSync())

	// A directory in the way of the .tmp file makes every full checkpoint fail.
	blocker := cp + ".tmp"
	require.NoError(t, os.Mkdir(blocker, 0700))
	run.UpdateJob(walJob("a", 2))
	require.NoError(t, ws.JobUpdate(run.Jobs["a"]), "updates must keep working while checkpoints fail")
	require.Error(t, ws.CheckpointSync())
	sealed, _ := filepath.Glob(filepath.Join(dir, "*.sealed.*"))
	require.NotEmpty(t, sealed)

	require.NoError(t, os.Remove(blocker))
	require.Eventually(t, func() bool {
		require.NoError(t, ws.JobUpdate(run.Jobs["a"]))
		time.Sleep(20 * time.Millisecond)
		sealed, _ := filepath.Glob(filepath.Join(dir, "*.sealed.*"))
		return len(sealed) == 0
	}, 10*time.Second, 30*time.Millisecond, "an update after the backoff must retry the checkpoint")
}

func TestJsonSerializer_LogRecovery(t *testing.T) {
	t.Parallel()
	const base = `{"Name":"n","Jobs":{},"Overall":{}}`
	const good = `{"v":1,"op":"job","job":{"Id":"a","State":"s","C":{"Count":1}}}` + "\n"
	cases := []struct {
		name     string
		files    map[string]string
		wantErr  bool
		wantJobs int
	}{
		{"log is replayed", map[string]string{"state.json": base, "state.incremental.jsonl": good}, false, 1},
		{"last line cut short", map[string]string{"state.json": base, "state.incremental.jsonl": good + `{"v":1,"op":"jo`}, false, 1},
		{"corrupt line in the middle", map[string]string{"state.json": base, "state.incremental.jsonl": "{bad\n" + good}, true, 0},
		{"corrupt complete last line", map[string]string{"state.json": base, "state.incremental.jsonl": good + "{bad\n"}, true, 0},
		{"first checkpoint cut short", map[string]string{"state.json.tmp": `{"Name":"n","Jo`}, false, 0},
		{"logs without a checkpoint", map[string]string{"state.incremental.sealed.000003.jsonl": good, "state.incremental.jsonl": good}, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cp := filepath.Join(dir, "state.json")
			for name, data := range tc.files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0600))
			}
			ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, run.Jobs, tc.wantJobs)
			if _, hasCheckpoint := tc.files["state.json"]; !hasCheckpoint {
				require.Empty(t, dirNames(t, dir), "leftovers of a run with no checkpoint must be deleted")
			}

			// New updates must be readable after whatever was left behind.
			run.UpdateJob(walJob("b", 2))
			require.NoError(t, ws.JobUpdate(run.Jobs["b"]))
			ws2, run2, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(copyDirWhenQuiet(t, ws, dir), "state.json"))
			require.NoError(t, err)
			require.Len(t, run2.Jobs, tc.wantJobs+1)
			require.NoError(t, ws2.Close())
			require.NoError(t, ws.Close())
		})
	}
}

// copyDirWhenQuiet copies dir while no checkpoint is renaming or deleting files.
func copyDirWhenQuiet(t *testing.T, ws *JsonSerializer[MyOverallContext, MyJobContext], dir string) string {
	t.Helper()
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.waitIdleLocked()
	return copyDir(t, dir)
}

// slowLog is a Serializer whose writes take a while, recording which updates have been saved.
type slowLog struct {
	NilSerializer[MyOverallContext, MyJobContext]
	saved sync.Map
}

func (s *slowLog) JobUpdate(job Job[MyJobContext]) error {
	time.Sleep(10 * time.Millisecond)
	s.saved.Store(job.C.Name+"/"+job.State, true)
	return nil
}

func TestProcessor_LogsUpdateBeforeNextStepStarts(t *testing.T) {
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
		run.AddJobWithState(MyJobContext{Name: fmt.Sprint("job", i)}, "first")
	}
	p, err := NewProcessor(MyAppContext{}, states, log, &NilStatusListener{})
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), run))
	require.Zero(t, early.Load(), "steps started before the update that led to them was saved")
}

type cloneInner struct{ Tags map[string]int }

type cloneJC struct {
	M      map[string]int
	Nested map[string][]*cloneInner
	Any    any
	When   *time.Time
	Client *cloneInner `json:"-"`
	Self   *cloneJC    `json:",omitempty"`
	cache  map[string]int
}

func TestCloneContext(t *testing.T) {
	t.Parallel()
	now := time.Now()
	orig := cloneJC{
		M:      map[string]int{"a": 1},
		Nested: map[string][]*cloneInner{"x": {{Tags: map[string]int{"t": 1}}}},
		Any:    map[string]any{"list": []any{"v"}},
		When:   &now,
		Client: &cloneInner{},
		cache:  map[string]int{"c": 1},
	}
	got := cloneContext(orig)
	require.Equal(t, orig, got)
	require.Same(t, orig.Client, got.Client, "fields that are not persisted stay shared")
	got.cache["c"] = 2
	require.Equal(t, 2, orig.cache["c"], "unexported fields keep their original value")

	got.M["a"] = 2
	got.Nested["x"][0].Tags["t"] = 2
	got.Any.(map[string]any)["list"].([]any)[0] = "changed"
	require.Equal(t, 1, orig.M["a"])
	require.Equal(t, 1, orig.Nested["x"][0].Tags["t"])
	require.Equal(t, "v", orig.Any.(map[string]any)["list"].([]any)[0])

	require.Nil(t, cloneContext[map[string]int](nil))
	require.Nil(t, cloneContext[any](nil))
	cyclic := &cloneJC{}
	cyclic.Self = cyclic
	c := cloneContext(cyclic)
	require.NotSame(t, cyclic, c)
	require.Same(t, c, c.Self)
}

// Run with -race: Exec changes a map in its job context while full checkpoints read the run.
func TestProcessor_ExecMayChangeMapsInPlace(t *testing.T) {
	t.Parallel()
	ws, run, err := NewJsonSerializer[MyOverallContext, cloneJC](filepath.Join(t.TempDir(), "state.json"))
	require.NoError(t, err)
	for i := 0; i < 200; i++ {
		run.AddJobWithState(cloneJC{M: map[string]int{}}, "work")
	}
	states := []State[MyAppContext, MyOverallContext, cloneJC]{
		{TriggerState: "work", Concurrency: 16, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc cloneJC) (cloneJC, string, []KickRequest[cloneJC], error) {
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

type dirtyJC struct {
	Map    map[string]string
	Nested map[string][]string
	Slice  []string
	Ptr    *string
}

// A full write that happens while Exec is halfway through changing a job must save the job as it was before
// that Exec started, and must save the changes once it has finished.
func TestProcessor_FullWriteHasNoDirtyReads(t *testing.T) {
	t.Parallel()
	cp := filepath.Join(t.TempDir(), "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, dirtyJC](cp)
	require.NoError(t, err)
	value := func(s string) dirtyJC {
		return dirtyJC{Map: map[string]string{"k": s}, Nested: map[string][]string{"k": {s}}, Slice: []string{s}, Ptr: &s}
	}
	run.AddJobWithState(value("clean"), "work")

	halfway, release := make(chan struct{}), make(chan struct{})
	states := []State[MyAppContext, MyOverallContext, dirtyJC]{
		{TriggerState: "work", Concurrency: 1, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc dirtyJC) (dirtyJC, string, []KickRequest[dirtyJC], error) {
			jc.Map["k"], jc.Nested["k"][0], jc.Slice[0], *jc.Ptr = "dirty", "dirty", "dirty", "dirty"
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
	syncErr := ws.CheckpointSync()
	during := saved()
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, syncErr)
	assert.Equal(t, "work", during.State)
	assert.Equal(t, value("clean"), during.C, "the full write saved changes from an Exec that had not finished")

	require.NoError(t, ws.Close())
	after := saved()
	assert.Equal(t, "done", after.State)
	assert.Equal(t, value("finished"), after.C)
}
