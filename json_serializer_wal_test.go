package jorb

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatedOC blocks while being marshaled whenever a gate is set. Only a full write marshals the overall context,
// so this freezes a Close midway.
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

// waitForFullWrite returns once no full write is running.
func waitForFullWrite[OC, JC any](ws *JsonSerializer[OC, JC]) {
	ws.ckMu.Lock()
	defer ws.ckMu.Unlock()
}

// startFullWrite does the first half of a full write. The returned function does the rest.
func startFullWrite[OC, JC any](t *testing.T, ws *JsonSerializer[OC, JC]) func() {
	t.Helper()
	ws.ckMu.Lock()
	ws.appendMu.Lock()
	snap, err := ws.startCheckpoint()
	ws.appendMu.Unlock()
	require.NoError(t, err)
	return func() {
		defer ws.ckMu.Unlock()
		require.NoError(t, ws.finishCheckpoint(snap))
	}
}

// fullWrite does one full write now and returns its error.
func fullWrite[OC, JC any](ws *JsonSerializer[OC, JC]) error {
	ws.ckMu.Lock()
	defer ws.ckMu.Unlock()
	return ws.checkpoint()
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
	ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
	require.NoError(t, err)

	run.UpdateJob(walJob("idle", 0))
	j := walJob("busy", 1)
	run.UpdateJob(j)
	finish := startFullWrite(t, ws)
	require.NoError(t, ws.JobUpdate(j))
	require.NoFileExists(t, cp)

	crashed := copyDir(t, dir)
	ws2, run2, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(crashed, "state.json"))
	require.NoError(t, err)
	require.Empty(t, run2.Jobs, "the log only has some of the jobs, so it must not be taken for the run")
	require.Empty(t, logFiles(t, crashed), "logs of a run that can't be resumed must be deleted")
	require.NoError(t, ws2.Close())

	finish()
	require.NoError(t, ws.Close())
}

func TestJsonSerializer_UpdatesContinueDuringFullWriteAndSurviveCrash(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cp := filepath.Join(dir, "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
	require.NoError(t, err)

	run.UpdateJob(walJob("idle", 0))
	update := func(n int) {
		j := walJob("busy", n)
		run.UpdateJob(j)
		assert.NoError(t, ws.JobUpdate(j))
	}
	update(1)
	waitForFullWrite(ws)

	ws.ckMu.Lock() // so that this update only goes to the log
	update(2)
	ws.ckMu.Unlock()
	finish := startFullWrite(t, ws) // has a snapshot with Count 2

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
	ws2, run2, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(crashed, "state.json"))
	require.NoError(t, err)
	require.Equal(t, 50, run2.Jobs["busy"].C.Count, "every logged update must survive a crash during a full write")
	require.Contains(t, run2.Jobs, "idle")
	require.NoError(t, ws2.Close())

	// The next update after the full write finishes starts another one, with everything so far.
	finish()
	update(51)
	waitForFullWrite(ws)
	data, err := os.ReadFile(cp)
	require.NoError(t, err)
	var r Run[MyOverallContext, MyJobContext]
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

			// It stays failed even when writing would work again.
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

// The old log must outlive the full write that replaces it: until the new state file is in place, the log is
// the only copy of its updates.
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

	// A folder in place of the state file lets the .tmp file be written but makes the rename fail.
	require.NoError(t, os.Remove(cp))
	require.NoError(t, os.Mkdir(cp, 0700))
	run.UpdateJob(walJob("a", 2))
	require.NoError(t, ws.JobUpdate(run.Jobs["a"]))
	waitForFullWrite(ws)
	require.FileExists(t, cp+".tmp", "the write must have got as far as the rename")
	require.Error(t, ws.Close())
	require.Len(t, oldLogs(t, dir), 1)

	// With the previous state file back, the update comes from the log.
	require.NoError(t, os.Remove(cp))
	require.NoError(t, os.WriteFile(cp, saved, 0600))
	_, run2, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
	require.NoError(t, err)
	require.Equal(t, 2, run2.Jobs["a"].C.Count)
}

func TestJsonSerializer_FailedLogWriteStopsSaving(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(dir, "state.json"))
	require.NoError(t, err)
	run.UpdateJob(walJob("a", 1))
	require.NoError(t, ws.JobUpdate(run.Jobs["a"]))
	waitForFullWrite(ws)

	require.NoError(t, ws.appendFile.Close()) // makes the next write to the log fail
	before := copyDir(t, dir)
	run.UpdateJob(walJob("a", 2))
	require.ErrorContains(t, ws.JobUpdate(run.Jobs["a"]), "write to log")
	require.ErrorContains(t, ws.JobUpdate(run.Jobs["a"]), "write to log")
	require.ErrorContains(t, ws.Close(), "write to log")
	requireSameFiles(t, before, dir)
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

// A signal handler and a deferred Close can both call Close. Neither may return before the run is saved.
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

// v0.0.18 looked for old logs with filepath.Glob, which missed them when the path had characters like [ in it.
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

func TestJsonSerializer_OpensLeftoverFiles(t *testing.T) {
	t.Parallel()
	state := func(count int) string {
		return fmt.Sprintf(`{"Name":"n","Jobs":{"a":{"Id":"a","State":"s","C":{"Count":%d}}},"Overall":{}}`, count)
	}
	line := func(count int) string {
		return fmt.Sprintf(`{"v":1,"op":"job","job":{"Id":"a","State":"s","C":{"Count":%d}}}`, count) + "\n"
	}
	const (
		log1 = "state.incremental.sealed.000001.jsonl"
		log2 = "state.incremental.sealed.000002.jsonl"
		log9 = "state.incremental.sealed.000010.jsonl"
		cur  = "state.incremental.jsonl"
	)
	cases := []struct {
		name      string
		files     map[string]string
		wantCount int    // 0 means an empty run
		wantErr   string // the file and line it must name
	}{
		{"state file only", map[string]string{"state.json": state(1)}, 1, ""},
		{"current log", map[string]string{"state.json": state(1), cur: line(2) + line(3)}, 3, ""},
		{"old and current log", map[string]string{"state.json": state(1), log1: line(2), cur: line(3)}, 3, ""},
		{"several old logs from v0.0.18", map[string]string{"state.json": state(1), log1: line(2), log2: line(3), log9: line(4)}, 4, ""},
		{"interrupted full write, no logs", map[string]string{"state.json": state(1), "state.json.tmp": strings.Repeat("x", 10_000)}, 1, ""},
		{"interrupted full write", map[string]string{"state.json": state(1), "state.json.tmp": `{"Na`, log1: line(2)}, 2, ""},
		{"interrupted first full write", map[string]string{"state.json.tmp": `{"Na`, log1: line(2)}, 0, ""},
		{"logs without a state file", map[string]string{log1: line(2), cur: line(3)}, 0, ""},
		{"last line cut short", map[string]string{"state.json": state(1), cur: line(2) + `{"v":1,"op":"jo`}, 0, cur + ": line 2"},
		{"bad last line", map[string]string{"state.json": state(1), cur: line(2) + "{bad\n"}, 0, cur + ": line 2"},
		{"bad first line", map[string]string{"state.json": state(1), cur: "{bad\n" + line(2)}, 0, cur + ": line 1"},
		{"bad line in the old log", map[string]string{"state.json": state(1), log1: line(2) + "{bad\n", cur: line(3)}, 0, log1 + ": line 2"},
		{"bad state file", map[string]string{"state.json": `{"Na`, cur: line(2)}, 0, "state.json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cp := filepath.Join(dir, "state.json")
			for name, data := range tc.files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0600))
			}
			before := copyDir(t, dir)
			ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				requireSameFiles(t, before, dir)
				return
			}
			require.NoError(t, err)

			if tc.wantCount == 0 {
				require.Empty(t, run.Jobs)
				require.Empty(t, logFiles(t, dir))
			} else {
				require.Equal(t, tc.wantCount, run.Jobs["a"].C.Count)
				require.Empty(t, logFiles(t, dir))
				// What the logs added must be in the state file now that they are gone.
				_, run2, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(copyDir(t, dir), "state.json"))
				require.NoError(t, err)
				require.Equal(t, tc.wantCount, run2.Jobs["a"].C.Count)
			}

			// Saving must work whatever was left behind. Check after one full write, because a second would hide
			// leftover data that the first one failed to replace.
			run.UpdateJob(walJob("b", 1))
			require.NoError(t, ws.JobUpdate(run.Jobs["b"]))
			waitForFullWrite(ws)
			require.Equal(t, len(run.Jobs), checkpointJobs(t, cp))
			require.NoError(t, ws.JobUpdate(run.Jobs["b"]))
			require.NoError(t, ws.Close())
			require.Equal(t, len(run.Jobs), checkpointJobs(t, cp))
			require.NoFileExists(t, cp+".tmp")
		})
	}
}

// slowLog is a Serializer whose writes take a while, recording which updates have been saved.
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

type mapJC struct{ M map[string]int }

// Run with -race: Exec changes a map in its job context while full writes read the run.
func TestProcessor_ExecMayChangeMapsInPlace(t *testing.T) {
	t.Parallel()
	ws, run, err := NewJsonSerializer[MyOverallContext, mapJC](filepath.Join(t.TempDir(), "state.json"))
	require.NoError(t, err)
	for i := 0; i < 200; i++ {
		run.AddJobWithState(mapJC{M: map[string]int{}}, "work")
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

// ownJSON writes its own JSON, from an exported map.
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

// A full write that happens while Exec is halfway through changing a job must save the job as it was before
// that Exec started, and must save the changes once it has finished.
func TestProcessor_FullWriteHasNoDirtyReads(t *testing.T) {
	t.Parallel()
	cp := filepath.Join(t.TempDir(), "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, dirtyJC](cp)
	require.NoError(t, err)
	value := func(s string) dirtyJC {
		return dirtyJC{Own: ownJSON{map[string]string{"k": s}}, Map: map[string]string{"k": s}, Nested: map[string][]string{"k": {s}}, Slice: []string{s}, Ptr: &s, Big: big.NewInt(int64(len(s)))}
	}
	run.AddJobWithState(value("clean"), "work")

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

// lockedMap guards its map with its own lock, also while it is written to JSON.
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
	Step   int
	Counts *struct{ Map lockedMap } // the lock is inside a plain struct behind a pointer
}

// runCounts runs jobs that each add 1 to every count in each of their steps.
func runCounts[OC any](t *testing.T, s Serializer[OC, countsJC], run *Run[OC, countsJC], steps int) {
	t.Helper()
	p, err := NewProcessor(MyAppContext{}, []State[MyAppContext, OC, countsJC]{
		{TriggerState: "work", Concurrency: 8, Exec: func(_ context.Context, _ MyAppContext, _ OC, jc countsJC) (countsJC, string, []KickRequest[countsJC], error) {
			for i := 0; i < 100; i++ {
				jc.Counts.Map.mu.Lock()
				jc.Counts.Map.m[fmt.Sprint(i)]++
				jc.Counts.Map.mu.Unlock()
			}
			if jc.Step++; jc.Step == steps {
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

// A type that locks itself must keep working while full writes run, whether each job has its own or all jobs
// share one. A shared one must be saved for every job as it was at the end.
func TestProcessor_SavesTypesThatLockThemselves(t *testing.T) {
	t.Parallel()
	const jobs, steps = 50, 20
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprint("shared=", shared), func(t *testing.T) {
			cp := filepath.Join(t.TempDir(), "state.json")
			ws, run, err := NewJsonSerializer[MyOverallContext, countsJC](cp)
			require.NoError(t, err)
			jc, want := newCountsJC(), steps
			for i := 0; i < jobs; i++ {
				if !shared {
					jc = newCountsJC()
				}
				run.AddJobWithState(jc, "work")
			}
			if shared {
				want = jobs * steps
			}
			runCounts[MyOverallContext](t, ws, run, steps)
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

// Without a JsonSerializer nothing may read or keep the jobs' data.
func TestProcessor_NilSerializerDoesNotEncodeJobs(t *testing.T) {
	t.Parallel()
	run := NewRun[MyOverallContext, countsJC]("nil", MyOverallContext{})
	jc := newCountsJC()
	for i := 0; i < 50; i++ {
		run.AddJobWithState(jc, "work")
	}
	runCounts[MyOverallContext](t, nil, run, 20)
	require.Equal(t, 50*20, jc.Counts.Map.m["99"])
	require.Nil(t, run.encoded)
}

func TestProcessor_ExecFailsWhenJobCannotBeEncoded(t *testing.T) {
	t.Parallel()
	ws, run, err := NewJsonSerializer[MyOverallContext, any](filepath.Join(t.TempDir(), "state.json"))
	require.NoError(t, err)
	run.AddJobWithState(func() {}, "work")
	states := []State[MyAppContext, MyOverallContext, any]{
		{TriggerState: "work", Concurrency: 1, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc any) (any, string, []KickRequest[any], error) {
			t.Error("a step ran that can't be saved")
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

// Kicks that share data with their parent and with each other, one of them running at a time, must get and save
// that data as it is.
func TestProcessor_KicksMaySharePartsOfTheirContext(t *testing.T) {
	t.Parallel()
	cp := filepath.Join(t.TempDir(), "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, sharingJC](cp)
	require.NoError(t, err)
	now, hidden := time.Now(), 0
	run.AddJobWithState(sharingJC{At: now, Any: map[string]any{"a": []any{1.0}}, Counts: map[string]int{}, Hidden: &hidden}, "parent")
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

// A program may collect results in Overall as soon as Exec returns, while the last full write still runs.
func TestJsonSerializer_OverallMayChangeDuringFullWrite(t *testing.T) {
	t.Parallel()
	cp := filepath.Join(t.TempDir(), "state.json")
	ws, run, err := NewJsonSerializer[map[string]int, MyJobContext](cp)
	require.NoError(t, err)
	run.Overall = map[string]int{"n": 1}
	run.UpdateJob(walJob("a", 1))
	saved := func() map[string]int {
		data, err := os.ReadFile(cp)
		require.NoError(t, err)
		var r struct{ Overall map[string]int }
		require.NoError(t, json.Unmarshal(data, &r))
		return r.Overall
	}

	finish := startFullWrite(t, ws)
	run.Overall["n"] = 2
	finish()
	require.Equal(t, map[string]int{"n": 1}, saved())
	require.NoError(t, ws.Close())
	require.Equal(t, map[string]int{"n": 2}, saved())
}

// pointerOC only has its own JSON when it is encoded through a pointer, and can't be read back from that.
type pointerOC struct{ A int }

func (p *pointerOC) MarshalJSON() ([]byte, error) { return []byte(`"custom"`), nil }

// Run files have always had Overall encoded as a value, so that must stay.
func TestJsonSerializer_EncodesOverallAsValue(t *testing.T) {
	t.Parallel()
	cp := filepath.Join(t.TempDir(), "state.json")
	ws, run, err := NewJsonSerializer[pointerOC, MyJobContext](cp)
	require.NoError(t, err)
	run.Overall.A = 7
	run.UpdateJob(walJob("a", 1))
	require.NoError(t, ws.Close())
	_, run, err = NewJsonSerializer[pointerOC, MyJobContext](cp)
	require.NoError(t, err)
	require.Equal(t, 7, run.Overall.A)
}

func TestJsonSerializer_SavesAllJobsOfReplacedRun(t *testing.T) {
	t.Parallel()
	cp := filepath.Join(t.TempDir(), "state.json")
	ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
	require.NoError(t, err)
	run.encoded = nil // what *run = *NewRun(...) does
	run.UpdateJob(walJob("waiting", 1))
	run.UpdateJob(walJob("finished", 1))
	require.NoError(t, run.startRunning())
	require.NoError(t, ws.JobUpdate(run.Jobs["finished"]))
	waitForFullWrite(ws)
	require.Equal(t, 2, checkpointJobs(t, cp))
}

const unknownStateDirEnv = "JORB_UNKNOWN_STATE_DIR"

// unknownStateStates has a second step that ends in next and kicks a job in state kick.
func unknownStateStates(second func(), next, kick string) []State[MyAppContext, MyOverallContext, MyJobContext] {
	return []State[MyAppContext, MyOverallContext, MyJobContext]{
		{TriggerState: "first", Concurrency: 1, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc MyJobContext) (MyJobContext, string, []KickRequest[MyJobContext], error) {
			jc.Count++
			return jc, "second", nil, nil
		}},
		{TriggerState: "second", Concurrency: 1, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc MyJobContext) (MyJobContext, string, []KickRequest[MyJobContext], error) {
			second()
			jc.Count++
			return jc, next, []KickRequest[MyJobContext]{{C: MyJobContext{}, State: kick}}, nil
		}},
		{TriggerState: "done", Terminal: true},
	}
}

// A step that returns a state that doesn't exist must stop the program without saving that state, so that the
// corrected program can finish the run. The program exits, so it runs in a child process.
func TestProcessor_UnknownStateStopsWithoutSaving(t *testing.T) {
	if dir := os.Getenv(unknownStateDirEnv); dir != "" {
		cp := filepath.Join(dir, "state.json")
		ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](cp)
		require.NoError(t, err)
		run.UpdateJob(walJob("a", 0))
		j := run.Jobs["a"]
		j.State = "first"
		run.Jobs["a"] = j
		p, err := NewProcessor(MyAppContext{}, unknownStateStates(func() { waitForFullWrite(ws) }, os.Getenv("NEXT"), os.Getenv("KICK")), ws, nil)
		require.NoError(t, err)
		require.NoError(t, p.Exec(context.Background(), run))
		return
	}
	t.Parallel()
	for _, tc := range []struct{ next, kick, want string }{
		{"typo", "done", `Job a has unknown state "typo"`},
		{"", "done", `Job a has unknown state ""`},
		{"done", "typo", `Job a->0 has unknown state "typo"`},
	} {
		t.Run(tc.want, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestProcessor_UnknownStateStopsWithoutSaving$")
			cmd.Env = append(os.Environ(), unknownStateDirEnv+"="+dir, "NEXT="+tc.next, "KICK="+tc.kick)
			out, err := cmd.CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(out), tc.want)
			require.NotContains(t, string(out), "panic")

			ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(dir, "state.json"))
			require.NoError(t, err)
			require.Len(t, run.Jobs, 1)
			require.Equal(t, "second", run.Jobs["a"].State)
			p, err := NewProcessor(MyAppContext{}, unknownStateStates(func() {}, "done", "done"), ws, nil)
			require.NoError(t, err)
			require.NoError(t, p.Exec(context.Background(), run))
			require.NoError(t, ws.Close())
			require.Len(t, run.Jobs, 2)
			require.Equal(t, 2, run.Jobs["a"].C.Count)
			require.Equal(t, "done", run.Jobs["a"].State)
		})
	}
}
