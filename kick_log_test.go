package jorb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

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
	parent := first[3]
	require.Equal(t, STATE_DONE, parent.State)
	for i, child := range first[:3] {
		require.Equal(t, fmt.Sprintf("%s->%d", parent.Id, i), child.Id)
		require.Equal(t, "child", child.State)
	}
}

// A crash can cut the log at any byte. The parent must never come back as done with kicks missing.
func TestJsonSerializer_CutLogNeverLosesKicks(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ws, _, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(dir, "run.json"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })
	require.NoError(t, ws.JobUpdate(
		Job[MyJobContext]{Id: "p->0", State: "child"},
		Job[MyJobContext]{Id: "p->1", State: "child"},
		Job[MyJobContext]{Id: "p", State: STATE_DONE},
	))
	full, err := os.ReadFile(filepath.Join(dir, "run.incremental.jsonl"))
	require.NoError(t, err)

	cutPath := filepath.Join(dir, "cut.jsonl")
	for cut := 0; cut <= len(full); cut++ {
		require.NoError(t, os.WriteFile(cutPath, full[:cut], 0600))
		r := NewRun[MyOverallContext, MyJobContext]("cut", MyOverallContext{})
		if err := replayJSONLFile(cutPath, r, 1<<20); err != nil {
			continue // a half-written line is reported, not loaded
		}
		if _, done := r.Jobs["p"]; done {
			require.Len(t, r.Jobs, 3, "cut at byte %d of %d", cut, len(full))
		}
	}
}
