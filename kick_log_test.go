package jorb

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func kickStates(kicks int, kickedState string) []State[MyAppContext, MyOverallContext, MyJobContext] {
	return []State[MyAppContext, MyOverallContext, MyJobContext]{
		{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  1,
			Exec: func(ctx context.Context, ac MyAppContext, oc MyOverallContext, jc MyJobContext) (MyJobContext, string, []KickRequest[MyJobContext], error) {
				var out []KickRequest[MyJobContext]
				for i := 0; i < kicks; i++ {
					out = append(out, KickRequest[MyJobContext]{C: MyJobContext{Count: i}, State: kickedState})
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
	p, err := NewProcessor(MyAppContext{}, kickStates(3, "child"), s, nil)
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

// A full write can start at any moment. If the run had a done job without its kicks then, a crash would lose the kicks.
func TestProcessor_SnapshotNeverShowsDoneParentWithoutKicks(t *testing.T) {
	t.Parallel()

	const parents, kicks = 20, 2000
	ws, r, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(t.TempDir(), "run.json"))
	require.NoError(t, err)
	for i := 0; i < parents; i++ {
		r.AddJob(MyJobContext{})
	}
	p, err := NewProcessor(MyAppContext{}, kickStates(kicks, STATE_DONE), ws, nil)
	require.NoError(t, err)

	execDone := make(chan error, 1)
	go func() { execDone <- p.Exec(context.Background(), r) }()

	for running := true; running; {
		select {
		case err := <-execDone:
			require.NoError(t, err)
			running = false
		default:
		}
		doneParents, children := 0, 0
		r.m.Lock()
		for id, job := range r.encoded {
			if strings.Contains(id, "->") {
				children++
			} else if bytes.Contains(job, []byte(`"State":"`+STATE_DONE+`"`)) {
				doneParents++
			}
		}
		r.m.Unlock()
		require.Equal(t, doneParents*kicks, children)
	}
	require.Len(t, r.encoded, parents*(1+kicks))
	require.NoError(t, ws.Close())
}

func TestJsonSerializer_CutLogNeverLosesKicks(t *testing.T) {
	t.Parallel()

	const kicks = 3
	dir := t.TempDir()
	ws, r, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(dir, "run.json"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })
	r.AddJob(MyJobContext{})
	p, err := NewProcessor(MyAppContext{}, kickStates(kicks, STATE_DONE), ws, nil)
	require.NoError(t, err)
	ws.fullWriteMu.Lock() // no full write can start, so the log keeps every line
	err = p.Exec(context.Background(), r)
	ws.fullWriteMu.Unlock()
	require.NoError(t, err)

	full, err := os.ReadFile(filepath.Join(dir, "run.incremental.jsonl"))
	require.NoError(t, err)
	require.Equal(t, kicks+1, bytes.Count(full, []byte("\n")))

	cutPath := filepath.Join(dir, "cut.jsonl")
	for cut := 0; cut <= len(full); cut++ {
		require.NoError(t, os.WriteFile(cutPath, full[:cut], 0600))
		got := NewRun[MyOverallContext, MyJobContext]("cut", MyOverallContext{})
		err := applyLog(cutPath, got, 1<<20)

		atLineEnd := cut == 0 || full[cut-1] == '\n' || full[cut] == '\n'
		if !atLineEnd {
			require.Error(t, err, "cut at byte %d of %d", cut, len(full))
			continue
		}
		require.NoError(t, err, "cut at byte %d of %d", cut, len(full))
		for id := range got.Jobs {
			if !strings.Contains(id, "->") {
				require.Len(t, got.Jobs, kicks+1, "parent restored without all its kicks, cut at byte %d", cut)
			}
		}
	}
	complete := NewRun[MyOverallContext, MyJobContext]("full", MyOverallContext{})
	require.NoError(t, applyLog(filepath.Join(dir, "run.incremental.jsonl"), complete, 1<<20))
	require.Len(t, complete.Jobs, kicks+1)
}
