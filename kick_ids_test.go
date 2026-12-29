package jorb

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

type kickRun = Run[MyOverallContext, MyJobContext]

// kickOnce returns a state that kicks one job into kickedState, named after the state that kicked it, and
// then moves to next.
func kickOnce(name, next, kickedState string) State[MyAppContext, MyOverallContext, MyJobContext] {
	return State[MyAppContext, MyOverallContext, MyJobContext]{
		TriggerState: name,
		Concurrency:  1,
		Exec: func(ctx context.Context, ac MyAppContext, oc MyOverallContext, jc MyJobContext) (MyJobContext, string, []KickRequest[MyJobContext], error) {
			return jc, next, []KickRequest[MyJobContext]{{C: MyJobContext{Name: "from " + name}, State: kickedState}}, nil
		},
	}
}

func terminalState(name string) State[MyAppContext, MyOverallContext, MyJobContext] {
	return State[MyAppContext, MyOverallContext, MyJobContext]{TriggerState: name, Terminal: true}
}

func execKicks(t *testing.T, r *kickRun, s Serializer[MyOverallContext, MyJobContext], states ...State[MyAppContext, MyOverallContext, MyJobContext]) {
	t.Helper()
	p, err := NewProcessor(MyAppContext{}, states, s, nil)
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), r))
}

func newKickRun() *kickRun {
	r := NewRun[MyOverallContext, MyJobContext]("kicks", MyOverallContext{})
	r.UpdateJob(Job[MyJobContext]{Id: "p", C: MyJobContext{Name: "parent"}, State: TRIGGER_STATE_NEW})
	return r
}

// requireJobNames checks that the run holds exactly the given jobs, as a map from job ID to C.Name.
func requireJobNames(t *testing.T, want map[string]string, r *kickRun) {
	t.Helper()
	got := map[string]string{}
	for id, j := range r.Jobs {
		got[id] = j.C.Name
	}
	require.Equal(t, want, got)
}

func TestKickIDs_ContinueAcrossStates(t *testing.T) {
	t.Parallel()

	r := newKickRun()
	execKicks(t, r, nil,
		kickOnce(TRIGGER_STATE_NEW, "b", STATE_DONE),
		kickOnce("b", STATE_DONE, STATE_DONE),
		terminalState(STATE_DONE))
	requireJobNames(t, map[string]string{"p": "parent", "p->0": "from new", "p->1": "from b"}, r)
}

func TestKickIDs_KickedJobsKickMoreThanOnce(t *testing.T) {
	t.Parallel()

	r := newKickRun()
	execKicks(t, r, nil,
		kickOnce(TRIGGER_STATE_NEW, STATE_DONE, "child"),
		kickOnce("child", "child2", STATE_DONE),
		kickOnce("child2", STATE_DONE, STATE_DONE),
		terminalState(STATE_DONE))
	requireJobNames(t, map[string]string{
		"p": "parent", "p->0": "from new", "p->0->0": "from child", "p->0->1": "from child2",
	}, r)
}

func TestKickIDs_ContinueAcrossRetries(t *testing.T) {
	t.Parallel()

	r := newKickRun()
	names := []string{"first", "second", "third"}
	execKicks(t, r, nil,
		State[MyAppContext, MyOverallContext, MyJobContext]{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  1,
			Exec: func(ctx context.Context, ac MyAppContext, oc MyOverallContext, jc MyJobContext) (MyJobContext, string, []KickRequest[MyJobContext], error) {
				kicks := []KickRequest[MyJobContext]{{C: MyJobContext{Name: names[jc.Count]}, State: STATE_DONE}}
				jc.Count++
				if jc.Count < len(names) {
					return jc, TRIGGER_STATE_NEW, kicks, errors.New("try again")
				}
				return jc, STATE_DONE, kicks, nil
			},
		},
		terminalState(STATE_DONE))
	requireJobNames(t, map[string]string{"p": "parent", "p->0": "first", "p->1": "second", "p->2": "third"}, r)
}

func TestKickIDs_ContinueAfterResume(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "run.json")
	ws, r, err := NewJsonSerializer[MyOverallContext, MyJobContext](path)
	require.NoError(t, err)
	r.UpdateJob(Job[MyJobContext]{Id: "p", C: MyJobContext{Name: "parent"}, State: TRIGGER_STATE_NEW})
	// "b" is terminal here, so the run stops between the two rounds of kicks.
	execKicks(t, r, ws, kickOnce(TRIGGER_STATE_NEW, "b", STATE_DONE), terminalState("b"), terminalState(STATE_DONE))
	require.NoError(t, ws.Close())

	ws, r, err = NewJsonSerializer[MyOverallContext, MyJobContext](path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })
	execKicks(t, r, ws, kickOnce("b", STATE_DONE, STATE_DONE), terminalState(STATE_DONE))
	requireJobNames(t, map[string]string{"p": "parent", "p->0": "from new", "p->1": "from b"}, r)
}

// A crash can save the jobs an Exec kicked but not the parent's new state. That Exec then runs again, and its kicks
// must replace the saved ones instead of adding more.
func TestKickIDs_SameWhenUnsavedExecRunsAgain(t *testing.T) {
	t.Parallel()

	s := &recordingSerializer{}
	execKicks(t, newKickRun(), s,
		kickOnce(TRIGGER_STATE_NEW, "b", STATE_DONE),
		kickOnce("b", STATE_DONE, STATE_DONE),
		terminalState(STATE_DONE))
	require.Len(t, s.batches, 2)
	secondRound := s.batches[1]

	restored := newKickRun()
	restored.updateJobs(s.batches[0])
	restored.updateJobs(secondRound[:len(secondRound)-1])
	require.Equal(t, "b", restored.Jobs["p"].State)

	execKicks(t, restored, nil, kickOnce("b", STATE_DONE, STATE_DONE), terminalState(STATE_DONE))
	requireJobNames(t, map[string]string{"p": "parent", "p->0": "from new", "p->1": "from b"}, restored)
}

// Runs saved by v0.0.18 have kicked jobs but no NextKick. In each of these the parent has already kicked p->0 and
// p->1 and is about to kick one more. The new job must be added without replacing them.
func TestKickIDs_ContinueInRunsFromOlderVersions(t *testing.T) {
	t.Parallel()

	const (
		parentNew = `{"Id":"p","C":{"Name":"parent"},"State":"new","StateErrors":{}}`
		parentB   = `{"Id":"p","C":{"Name":"parent"},"State":"b","StateErrors":{}}`
		kick0     = `{"Id":"p->0","C":{"Name":"old 0"},"State":"done","StateErrors":{}}`
		kick1     = `{"Id":"p->1","C":{"Name":"old 1"},"State":"done","StateErrors":{}}`
	)
	for _, tc := range []struct {
		name string
		file string   // the jobs in run.json
		log  []string // the jobs in the log
	}{
		{"all in the state file", `"p":` + parentB + `,"p->0":` + kick0 + `,"p->1":` + kick1, nil},
		{"all in the log", `"p":` + parentNew, []string{parentB, kick0, kick1}},
		{"split between the two", `"p":` + parentB + `,"p->0":` + kick0, []string{kick1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path := filepath.Join(dir, "run.json")
			require.NoError(t, os.WriteFile(path, []byte(`{"Name":"kicks","Jobs":{`+tc.file+`},"Overall":{}}`), 0600))
			var log string
			for _, job := range tc.log {
				log += `{"v":1,"op":"job","job":` + job + "}\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "run.incremental.jsonl"), []byte(log), 0600))

			ws, r, err := NewJsonSerializer[MyOverallContext, MyJobContext](path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = ws.Close() })
			execKicks(t, r, ws, kickOnce("b", STATE_DONE, STATE_DONE), terminalState(STATE_DONE))
			requireJobNames(t, map[string]string{"p": "parent", "p->0": "old 0", "p->1": "old 1", "p->2": "from b"}, r)
		})
	}
}

// The program can die after saving the kicks of a job's very first Exec but before saving the job. That looks like a
// run from an older version, because the parent hasn't counted those kicks. But here the Exec runs again, so its kicks
// must replace the saved ones.
func TestKickIDs_SameWhenFirstExecRunsAgain(t *testing.T) {
	t.Parallel()

	r := NewRun[MyOverallContext, MyJobContext]("kicks", MyOverallContext{})
	r.AddJob(MyJobContext{Name: "parent"})
	var parent string
	for id := range r.Jobs {
		parent = id
	}
	r.UpdateJob(Job[MyJobContext]{Id: parent + "->0", C: MyJobContext{Name: "saved before the crash"}, State: STATE_DONE, NextKick: 1})

	execKicks(t, r, nil, kickOnce(TRIGGER_STATE_NEW, STATE_DONE, STATE_DONE), terminalState(STATE_DONE))
	requireJobNames(t, map[string]string{parent: "parent", parent + "->0": "from new"}, r)
}

// Until NextKick is on disk, a crash that cuts the log short can make a parent kick the same jobs again under new names.
// So the first full write must already have it, also for jobs whose Exec hasn't returned yet.
func TestKickIDs_FirstFullWriteHasNextKick(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "run.json")
	ws, r, err := NewJsonSerializer[MyOverallContext, MyJobContext](path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })
	for _, id := range []string{"p", "q"} {
		r.UpdateJob(Job[MyJobContext]{Id: id, State: TRIGGER_STATE_NEW}) // without NextKick, like a job from v0.0.18
	}
	execs := 0
	var firstFullWrite []byte
	execKicks(t, r, ws,
		State[MyAppContext, MyOverallContext, MyJobContext]{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  1,
			Exec: func(ctx context.Context, ac MyAppContext, oc MyOverallContext, jc MyJobContext) (MyJobContext, string, []KickRequest[MyJobContext], error) {
				execs++
				if execs == 2 { // saving the first job started the first full write
					waitForFullWrite(ws)
					firstFullWrite, _ = os.ReadFile(path)
				}
				return jc, STATE_DONE, nil, nil
			},
		},
		terminalState(STATE_DONE))

	var saved struct {
		Jobs map[string]struct{ NextKick int }
	}
	require.NoError(t, json.Unmarshal(firstFullWrite, &saved))
	require.Len(t, saved.Jobs, 2)
	for id, job := range saved.Jobs {
		require.Equal(t, 1, job.NextKick, id)
	}
}
