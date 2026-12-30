package jorb_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/gaffo/jorb"
	"github.com/stretchr/testify/require"
)

// CR: what value does this set of tests provide, should they be in here?
// CR: there seems to be several other files with no stated purpose in the comments.

type (
	execFunc = func(context.Context, app, overall, job) (job, string, []jorb.KickRequest[job], error)
	state    = jorb.State[app, overall, job]
)

const stateUnknownError = "work-unknown-error"

func moveTo(next string) execFunc {
	return func(_ context.Context, _ app, _ overall, jc job) (job, string, []jorb.KickRequest[job], error) {
		return jc, next, nil, nil
	}
}

// runFile runs the states on the run saved in path, adding one job first if it is empty.
func runFile(t *testing.T, path string, states []state) *jorb.Run[overall, job] {
	t.Helper()
	serializer, run, err := jorb.NewJsonSerializer[overall, job](path)
	require.NoError(t, err)
	if run.IsEmpty() {
		run.AddJob(job{Name: "a"})
	}
	p, err := jorb.NewProcessor(app{}, states, serializer, &jorb.NilStatusListener{})
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), run))
	require.NoError(t, serializer.Close())
	return run
}

func onlyJob(t *testing.T, run *jorb.Run[overall, job]) jorb.Job[job] {
	t.Helper()
	require.Len(t, run.Jobs, 1)
	for _, j := range run.Jobs {
		return j
	}
	return jorb.Job[job]{}
}

func TestJobRunsAgainAfterEditingStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.json")
	states := func(next string) []state {
		return []state{
			{TriggerState: jorb.TRIGGER_STATE_NEW, Exec: moveTo(next), Concurrency: 1},
			{TriggerState: stateDone, Terminal: true},
			{TriggerState: stateUnknownError, Terminal: true},
		}
	}
	require.Equal(t, stateUnknownError, onlyJob(t, runFile(t, path, states(stateUnknownError))).State)
	require.Equal(t, stateUnknownError, onlyJob(t, runFile(t, path, states(stateDone))).State)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	edited := bytes.ReplaceAll(data, []byte(`"State":"work-unknown-error"`), []byte(`"State":"new"`))
	require.NoError(t, os.WriteFile(path, edited, 0o600))
	require.Equal(t, stateDone, onlyJob(t, runFile(t, path, states(stateDone))).State)
}

func TestTerminalStateWithExecRunsOnceTerminalIsTurnedOff(t *testing.T) {
	const stateSend = "send"
	path := filepath.Join(t.TempDir(), "run.json")
	states := func(hold bool) []state {
		return []state{
			{TriggerState: jorb.TRIGGER_STATE_NEW, Exec: moveTo(stateSend), Concurrency: 1},
			{TriggerState: stateSend, Exec: moveTo(stateDone), Concurrency: 1, Terminal: hold},
			{TriggerState: stateDone, Terminal: true},
		}
	}
	require.Equal(t, stateSend, onlyJob(t, runFile(t, path, states(true))).State)
	require.Equal(t, stateDone, onlyJob(t, runFile(t, path, states(false))).State)
}
