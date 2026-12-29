package jorb_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gaffo/jorb"
	"github.com/stretchr/testify/require"
)

type (
	execFunc = func(context.Context, app, overall, job) (job, string, []jorb.KickRequest[job], error)
	state    = jorb.State[app, overall, job]
)

func moveTo(next string) execFunc {
	return func(_ context.Context, _ app, _ overall, jc job) (job, string, []jorb.KickRequest[job], error) {
		return jc, next, nil, nil
	}
}

// runFile runs the states on the run saved in path, adding one job first if there is no such file.
func runFile(t *testing.T, path string, states []state) *jorb.Run[overall, job] {
	t.Helper()
	_, err := os.Stat(path)
	newRun := errors.Is(err, os.ErrNotExist)
	serializer, run, err := jorb.NewJsonSerializer[overall, job](path)
	require.NoError(t, err)
	if newRun {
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

// The README and package documentation must show the code of examples/quickstart.
func TestQuickstart_MatchesDocs(t *testing.T) {
	src, err := os.ReadFile("examples/quickstart/main.go")
	require.NoError(t, err)
	_, program, found := strings.Cut(string(src), "package main\n")
	require.True(t, found)
	program = "package main\n" + program

	readme, err := os.ReadFile("README.md")
	require.NoError(t, err)
	require.Contains(t, string(readme), "```go\n"+program+"```\n")

	doc, err := os.ReadFile("doc.go")
	require.NoError(t, err)
	comment := "//\t" + strings.ReplaceAll(strings.TrimSuffix(program, "\n"), "\n", "\n//\t") + "\n"
	comment = strings.ReplaceAll(comment, "//\t\n", "//\n")
	require.Contains(t, string(doc), comment)
}

func TestQuickstart_RunsAndResumes(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "quickstart.exe")
	out, err := exec.Command("go", "build", "-o", bin, "./examples/quickstart").CombinedOutput()
	require.NoError(t, err, string(out))

	for i := 0; i < 2; i++ {
		cmd := exec.Command(bin)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		require.Equal(t, 3, bytes.Count(out, []byte("done hello, ")), string(out))
		require.Equal(t, 3, bytes.Count(out, []byte("\n")), string(out))
	}
}

func TestFailedJobRunsAgainAfterEditingStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.json")
	states := func(next string) []state {
		return []state{
			{TriggerState: jorb.TRIGGER_STATE_NEW, Exec: moveTo(next), Concurrency: 1},
			{TriggerState: stateDone, Terminal: true},
			{TriggerState: stateFailed, Terminal: true},
		}
	}
	require.Equal(t, stateFailed, onlyJob(t, runFile(t, path, states(stateFailed))).State)
	require.Equal(t, stateFailed, onlyJob(t, runFile(t, path, states(stateDone))).State)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	edited := bytes.ReplaceAll(data, []byte(`"State":"failed"`), []byte(`"State":"new"`))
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

func TestSecondSetOfKicksReplacesTheFirst(t *testing.T) {
	const stateAgain = "again"
	kick := func(name, next string) execFunc {
		return func(_ context.Context, _ app, _ overall, jc job) (job, string, []jorb.KickRequest[job], error) {
			return jc, next, []jorb.KickRequest[job]{{C: job{Name: name}, State: stateDone}}, nil
		}
	}
	run := jorb.NewRun[overall, job]("kicks", overall{})
	run.AddJob(job{Name: "parent"})
	parent := onlyJob(t, run)
	p, err := jorb.NewProcessor(app{}, []state{
		{TriggerState: jorb.TRIGGER_STATE_NEW, Exec: kick("first", stateAgain), Concurrency: 1},
		{TriggerState: stateAgain, Exec: kick("second", stateDone), Concurrency: 1},
		{TriggerState: stateDone, Terminal: true},
	}, &jorb.NilSerializer[overall, job]{}, &jorb.NilStatusListener{})
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), run))

	require.Len(t, run.Jobs, 2)
	require.Equal(t, "second", run.Jobs[parent.Id+"->0"].C.Name)
}

func TestStepRunningWhenCanceledRunsAgainOnResume(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	states := []state{
		{
			TriggerState: jorb.TRIGGER_STATE_NEW,
			Concurrency:  1,
			Exec: func(_ context.Context, _ app, _ overall, jc job) (job, string, []jorb.KickRequest[job], error) {
				if calls.Add(1) == 1 {
					cancel()
				}
				return jc, stateDone, nil, nil
			},
		},
		{TriggerState: stateDone, Terminal: true},
	}
	run := jorb.NewRun[overall, job]("cancel", overall{})
	run.AddJob(job{Name: "a"})
	execOnce := func(ctx context.Context) error {
		p, err := jorb.NewProcessor(app{}, states, &jorb.NilSerializer[overall, job]{}, &jorb.NilStatusListener{})
		require.NoError(t, err)
		return p.Exec(ctx, run)
	}

	require.ErrorIs(t, execOnce(ctx), context.Canceled)
	require.Equal(t, jorb.TRIGGER_STATE_NEW, onlyJob(t, run).State)

	require.NoError(t, execOnce(context.Background()))
	require.Equal(t, stateDone, onlyJob(t, run).State)
	require.EqualValues(t, 2, calls.Load())
}
