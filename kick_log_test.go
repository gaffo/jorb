package jorb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingSerializer struct {
	NilSerializer[MyOverallContext, MyJobContext]
	mu      sync.Mutex
	batches [][]Job[MyJobContext]
}

func (s *recordingSerializer) JobUpdate(jobs ...Job[MyJobContext]) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batches = append(s.batches, jobs)
	return nil
}

func kickStates(kicks int) []State[MyAppContext, MyOverallContext, MyJobContext] {
	return []State[MyAppContext, MyOverallContext, MyJobContext]{
		{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  1,
			Exec: func(ctx context.Context, ac MyAppContext, oc MyOverallContext, jc MyJobContext) (MyJobContext, string, []KickRequest[MyJobContext], error) {
				var out []KickRequest[MyJobContext]
				for i := 0; i < kicks; i++ {
					out = append(out, KickRequest[MyJobContext]{C: MyJobContext{Count: i}, State: "child"})
				}
				return jc, STATE_DONE, out, nil
			},
		},
		{
			TriggerState: "child",
			Concurrency:  2,
			Exec: func(ctx context.Context, ac MyAppContext, oc MyOverallContext, jc MyJobContext) (MyJobContext, string, []KickRequest[MyJobContext], error) {
				return jc, STATE_DONE, nil, nil
			},
		},
		{TriggerState: STATE_DONE, Terminal: true},
	}
}

func TestProcessor_PersistsParentAndKicksTogether(t *testing.T) {
	t.Parallel()

	s := &recordingSerializer{}
	r := NewRun[MyOverallContext, MyJobContext]("kicks", MyOverallContext{})
	r.AddJob(MyJobContext{})
	p, err := NewProcessor(MyAppContext{}, kickStates(3), s, nil)
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), r))

	require.Len(t, r.Jobs, 4)
	require.Len(t, s.batches, 4, "one batch for parent+kicks, then one per finished child")
	first := s.batches[0]
	require.Len(t, first, 4)
	require.Equal(t, STATE_DONE, first[0].State)
	for i, child := range first[1:] {
		require.Equal(t, fmt.Sprintf("%s->%d", first[0].Id, i), child.Id)
		require.Equal(t, "child", child.State)
	}
}

// A crash can cut the log at any byte. The batch must come back whole or not at all, records before
// it must survive, and the run must always open.
func TestJsonSerializer_JobUpdateBatchAllOrNothingAtEveryCut(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ws, _, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(dir, "run.json"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })

	require.NoError(t, ws.JobUpdate(Job[MyJobContext]{Id: "before", State: STATE_DONE}))
	logPath := filepath.Join(dir, "run.incremental.jsonl")
	prefix, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.NoError(t, ws.JobUpdate(
		Job[MyJobContext]{Id: "p", State: STATE_DONE},
		Job[MyJobContext]{Id: "p->0", State: "child"},
		Job[MyJobContext]{Id: "p->1", State: "child"},
	))
	full, err := os.ReadFile(logPath)
	require.NoError(t, err)

	cutPath := filepath.Join(dir, "cut.jsonl")
	for cut := len(prefix); cut <= len(full); cut++ {
		require.NoError(t, os.WriteFile(cutPath, full[:cut], 0600))
		r := NewRun[MyOverallContext, MyJobContext]("cut", MyOverallContext{})
		require.NoError(t, replayJSONLFile(cutPath, r, 1<<20), "cut at byte %d", cut)

		want := 1
		if cut >= len(full)-1 { // only the trailing newline is missing
			want = 4
		}
		require.Len(t, r.Jobs, want, "cut at byte %d of %d", cut, len(full))
		require.Contains(t, r.Jobs, "before")
	}

	crashed := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(crashed, "run.incremental.jsonl"), full[:len(full)-10], 0600))
	ws2, r, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(crashed, "run.json"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws2.Close() })
	require.Len(t, r.Jobs, 1)
}

func TestJsonSerializer_CorruptCompleteLineStillFails(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "run.json")
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "run.incremental.jsonl"), []byte("{\"v\":1,\"op\n"), 0600))
	_, _, err := NewJsonSerializer[MyOverallContext, MyJobContext](path)
	require.Error(t, err)
}

func TestRun_AddJobPanicsDuringExecButKicksWork(t *testing.T) {
	t.Parallel()

	r := NewRun[MyOverallContext, MyJobContext]("guard", MyOverallContext{})
	r.AddJob(MyJobContext{})

	states := kickStates(2)
	kick := states[0].Exec
	states[0].Exec = func(ctx context.Context, ac MyAppContext, oc MyOverallContext, jc MyJobContext) (MyJobContext, string, []KickRequest[MyJobContext], error) {
		assert.PanicsWithValue(t, addJobDuringRunMessage, func() { r.AddJob(jc) })
		assert.PanicsWithValue(t, addJobDuringRunMessage, func() { r.AddJobWithState(jc, "child") })
		return kick(ctx, ac, oc, jc)
	}
	p, err := NewProcessor(MyAppContext{}, states, &NilSerializer[MyOverallContext, MyJobContext]{}, nil)
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), r))
	require.Len(t, r.Jobs, 3)

	r.AddJob(MyJobContext{})
	require.Len(t, r.Jobs, 4, "adding between runs is allowed")
	p, err = NewProcessor(MyAppContext{}, states, &NilSerializer[MyOverallContext, MyJobContext]{}, nil)
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), r))
}
