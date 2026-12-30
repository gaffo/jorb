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

// crashJC counts how often Exec ran for its job. The last Exec kicks as many jobs as Kicks says.
type crashJC struct {
	Name  string
	Execs map[string]int // a map, so that Exec changes the job that is being saved
	Kicks int
}

const execsPerJob = 3

// crashStates runs Exec execsPerJob times for each job, and calls ran each time with how often it has run by then.
func crashStates(ran func(name string, times int)) []State[MyAppContext, MyOverallContext, crashJC] {
	return []State[MyAppContext, MyOverallContext, crashJC]{
		{TriggerState: "work", Concurrency: 4, Exec: func(_ context.Context, _ MyAppContext, _ MyOverallContext, jc crashJC) (crashJC, string, []KickRequest[crashJC], error) {
			jc.Execs["n"]++
			ran(jc.Name, jc.Execs["n"])
			if jc.Execs["n"] < execsPerJob {
				return jc, "work", nil, nil
			}
			var kicks []KickRequest[crashJC]
			for i := 0; i < jc.Kicks; i++ {
				kicks = append(kicks, KickRequest[crashJC]{C: crashJC{Name: fmt.Sprintf("%s->%d", jc.Name, i), Execs: map[string]int{}}, State: "work"})
			}
			return jc, "done", kicks, nil
		}},
		{TriggerState: "done", Terminal: true},
	}
}

// slowFullWrites makes a full write take several JobUpdate calls. Each of them does only one of the calls in saveRun, so
// jobs are saved between all of those. It calls onChange whenever the files have changed, with the jobs that were
// just saved.
type slowFullWrites struct {
	*JsonSerializer[MyOverallContext, crashJC]
	todo     []func() error // the calls that the running full write still has to do
	onChange func(saved []Job[crashJC])
}

func (s *slowFullWrites) JobUpdate(jobs ...Job[crashJC]) error {
	if err := s.JsonSerializer.JobUpdate(jobs...); err != nil {
		return err
	}
	s.onChange(jobs)
	if len(s.todo) == 0 {
		s.logMu.Lock()
		snap, err := s.startFullWrite()
		s.logMu.Unlock()
		if err != nil {
			return err
		}
		s.todo = saveRunCalls(s.JsonSerializer, snap, s.oldLogPath)
	} else {
		if err := s.todo[0](); err != nil {
			return err
		}
		s.todo = s.todo[1:]
	}
	s.onChange(nil)
	return nil
}

// The program can be killed at any moment. This runs a processor and copies its files each time they change. Every copy
// must open with each job as it was last saved. When the run is then finished, Exec must run again only for what was not
// saved.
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
		run.UpdateJob(Job[crashJC]{
			Id:    id,
			State: "work",
			C: crashJC{
				Name:  id,
				Execs: map[string]int{},
				Kicks: kicks,
			},
			StateErrors: map[string][]string{},
		})
		saved[id] = encode(run.Jobs[id])
	}

	type moment struct {
		dir   string
		saved map[string]string
	}
	var moments []moment
	serializer := &slowFullWrites{JsonSerializer: ws, onChange: func(jobs []Job[crashJC]) {
		for _, job := range jobs {
			saved[job.Id] = encode(job)
		}
		moments = append(moments, moment{copyDir(t, dir), maps.Clone(saved)})
	}}
	ws.fullWriteMu.Lock() // only slowFullWrites does full writes
	p, err := NewProcessor(MyAppContext{}, crashStates(func(string, int) {}), serializer, &NilStatusListener{})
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
		got, execs := map[string]string{}, map[string]int{}
		for id, job := range run.Jobs {
			got[id], execs[id] = encode(job), job.C.Execs["n"]
			for k := 0; k < job.C.Kicks && job.State == "done"; k++ {
				require.Contains(t, run.Jobs, fmt.Sprintf("%s->%d", id, k), "moment %d: parent is done without its kicks", i)
			}
		}
		require.Equal(t, m.saved, got, "moment %d", i)

		// Finish the run from here. execs starts with what was saved, so it is only right if Exec runs once for each
		// that is missing.
		var mu sync.Mutex
		p, err := NewProcessor(MyAppContext{}, crashStates(func(id string, times int) {
			mu.Lock()
			defer mu.Unlock()
			execs[id]++
			assert.Equal(t, execs[id], times, "moment %d: Execs of %s", i, id)
		}), &NilSerializer[MyOverallContext, crashJC]{}, &NilStatusListener{})
		require.NoError(t, err)
		require.NoError(t, p.Exec(context.Background(), run))
		require.Len(t, execs, parents*(1+kicks), "moment %d", i)
		for id, n := range execs {
			require.Equal(t, execsPerJob, n, "moment %d: %s", i, id)
			require.Equal(t, "done", run.Jobs[id].State, "moment %d: %s", i, id)
		}
	}
	require.Less(t, beforeFirst, 10, "most moments must be after the first full write")
	t.Logf("%d moments, %d of them before the first full write had finished", len(moments), beforeFirst)
}
