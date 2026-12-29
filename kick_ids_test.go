package jorb

import (
	"context"
	"errors"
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

// A crash can save the kicks of a step but not the parent's new state. The parent then runs that step again,
// and must replace those kicks instead of adding more.
func TestKickIDs_SameWhenUnsavedStepRunsAgain(t *testing.T) {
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
