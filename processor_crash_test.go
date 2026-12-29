package jorb

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// crashJC counts the steps of its job. When a job with Kicks finishes, it kicks that many jobs.
type crashJC struct {
	Name  string
	Steps map[string]int // changed in place
	Kicks int
}

const crashSteps = 3

// crashStates runs each job through crashSteps steps and calls ran for each.
func crashStates(ran func(name string, step int)) []State[MyAppContext, MyOverallContext, crashJC] {
	return []State[MyAppContext, MyOverallContext, crashJC]{
		{TriggerState: "work", Concurrency: 4, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc crashJC) (crashJC, string, []KickRequest[crashJC], error) {
			jc.Steps["done"]++
			ran(jc.Name, jc.Steps["done"])
			if jc.Steps["done"] < crashSteps {
				return jc, "work", nil, nil
			}
			var kicks []KickRequest[crashJC]
			for i := 0; i < jc.Kicks; i++ {
				kicks = append(kicks, KickRequest[crashJC]{C: crashJC{Name: fmt.Sprintf("%s->%d", jc.Name, i), Steps: map[string]int{}}, State: "work"})
			}
			return jc, "done", kicks, nil
		}},
		{TriggerState: "done", Terminal: true},
	}
}

// steppedSerializer does the steps of a full write one at a time, one after each update, so updates arrive between
// all of them. It calls onChange whenever the files have changed, with the jobs that were just saved.
type steppedSerializer struct {
	*JsonSerializer[MyOverallContext, crashJC]
	steps    []func() error // what is left of the running full write
	onChange func(saved []Job[crashJC])
}

func (s *steppedSerializer) JobUpdate(jobs ...Job[crashJC]) error {
	if err := s.JsonSerializer.JobUpdate(jobs...); err != nil {
		return err
	}
	s.onChange(jobs)
	if len(s.steps) == 0 {
		s.logMu.Lock()
		snap, err := s.startFullWrite()
		s.logMu.Unlock()
		if err != nil {
			return err
		}
		s.steps = s.saveSteps(snap, s.oldLogPath)
	} else {
		if err := s.steps[0](); err != nil {
			return err
		}
		s.steps = s.steps[1:]
	}
	s.onChange(nil)
	return nil
}

// Runs a processor and copies its files after every update and after every step of a full write. A run opened from
// any of those copies must have every saved update, and must finish without losing or repeating a step.
func TestProcessor_ResumesFromAnyMoment(t *testing.T) {
	t.Parallel()
	const parents, kicks = 6, 2
	dir := t.TempDir()
	ws, run, err := NewJsonSerializer[MyOverallContext, crashJC](filepath.Join(dir, "state.json"))
	require.NoError(t, err)
	encode := func(job Job[crashJC]) string {
		data, err := json.Marshal(job)
		require.NoError(t, err)
		return string(data)
	}
	saved := map[string]string{} // the JSON of every job as it was last saved
	for i := 0; i < parents; i++ {
		id := fmt.Sprint("job", i)
		run.UpdateJob(Job[crashJC]{Id: id, State: "work", C: crashJC{Name: id, Steps: map[string]int{}, Kicks: kicks}, StateErrors: map[string][]string{}})
		saved[id] = encode(run.Jobs[id])
	}

	type moment struct {
		dir   string
		saved map[string]string
	}
	var moments []moment
	stepped := &steppedSerializer{JsonSerializer: ws, onChange: func(jobs []Job[crashJC]) {
		for _, job := range jobs {
			saved[job.Id] = encode(job)
		}
		moments = append(moments, moment{copyDir(t, dir), maps.Clone(saved)})
	}}
	ws.fullWriteMu.Lock() // only steppedSerializer does full writes
	p, err := NewProcessor(MyAppContext{}, crashStates(func(string, int) {}), stepped, &NilStatusListener{})
	require.NoError(t, err)
	require.NoError(t, p.Exec(context.Background(), run))
	ws.fullWriteMu.Unlock()
	require.NoError(t, ws.Close())

	beforeFirst := 0
	for i, m := range moments {
		hasState := slices.Contains(dirNames(t, m.dir), "state.json")
		_, run, err := NewJsonSerializer[MyOverallContext, crashJC](filepath.Join(m.dir, "state.json"))
		require.NoError(t, err)
		if !hasState { // no full write had finished, so the run starts again
			require.Empty(t, run.Jobs)
			beforeFirst++
			continue
		}
		got, steps := map[string]string{}, map[string]int{}
		for id, job := range run.Jobs {
			got[id], steps[id] = encode(job), job.C.Steps["done"]
			for k := 0; k < job.C.Kicks && job.State == "done"; k++ {
				require.Contains(t, run.Jobs, fmt.Sprintf("%s->%d", id, k), "moment %d: parent is done without its kicks", i)
			}
		}
		require.Equal(t, m.saved, got, "moment %d", i)

		// Finish the run from here. Each job must run exactly the steps that were not saved.
		var mu sync.Mutex
		p, err := NewProcessor(MyAppContext{}, crashStates(func(id string, step int) {
			mu.Lock()
			defer mu.Unlock()
			steps[id]++
			assert.Equal(t, steps[id], step, "moment %d: step of %s", i, id)
		}), &NilSerializer[MyOverallContext, crashJC]{}, &NilStatusListener{})
		require.NoError(t, err)
		require.NoError(t, p.Exec(context.Background(), run))
		require.Len(t, steps, parents*(1+kicks), "moment %d", i)
		for id, n := range steps {
			require.Equal(t, crashSteps, n, "moment %d: %s", i, id)
			require.Equal(t, "done", run.Jobs[id].State, "moment %d: %s", i, id)
		}
	}
	require.Less(t, beforeFirst, 10, "most moments must be after the first full write")
	t.Logf("%d moments, %d of them before the first full write had finished", len(moments), beforeFirst)
}
