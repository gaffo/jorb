// Tests for Run on its own, without a processor.

package jorb

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_addJobWithState(t *testing.T) {
	t.Parallel()
	r := NewRun[MyOverallContext, MyJobContext]("job", MyOverallContext{})
	r.addJobWithState(MyJobContext{Count: 0}, "other_state")
	assert.Equal(t, 1, len(r.Jobs))

	// Get the job ID (now a UUID)
	var jobID string
	var originalTime *time.Time
	for id, j := range r.Jobs {
		jobID = id
		assert.Equal(t, "other_state", j.State)
		originalTime = j.LastUpdate
		break
	}

	time.Sleep(1 * time.Second)

	r.UpdateJob(Job[MyJobContext]{
		Id: jobID,
		C: MyJobContext{
			Count: 1,
		},
		State: "other_state_2",
	})

	time.Sleep(1 * time.Second)
	// Number of jobs has not changed
	assert.Equal(t, 1, len(r.Jobs))
	// Job's state has been updated
	assert.Equal(t, "other_state_2", r.Jobs[jobID].State)
	// Job's time has been updated
	assert.NotEqual(t, originalTime, r.Jobs[jobID].LastUpdate)
}

func TestRun_IsEmpty(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.json")
	serializer, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](path)
	require.NoError(t, err)
	require.True(t, run.IsEmpty())
	run.AddJob(MyJobContext{})
	require.False(t, run.IsEmpty())
	require.NoError(t, serializer.Close())

	serializer, run, err = NewJsonSerializer[MyOverallContext, MyJobContext](path)
	require.NoError(t, err)
	require.False(t, run.IsEmpty(), "a saved run is resumed, not filled again")
	require.NoError(t, serializer.Close())
}

func TestRun_patchNextKickCounts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		jobs map[string]int // NextKick of each job before, by ID
		want map[string]int // and after
	}{
		{"no kicks yet", map[string]int{"p": 0}, map[string]int{"p": 0}},
		{"continues after the highest kick", map[string]int{"p": 0, "p->0": 0, "p->10": 0, "p->9": 0}, map[string]int{"p": 11, "p->0": 0, "p->10": 0, "p->9": 0}},
		{"a child that kicked children", map[string]int{"1": 0, "1->2": 0, "1->2->0": 0, "1->2->1": 0}, map[string]int{"1": 3, "1->2": 2, "1->2->0": 0, "1->2->1": 0}},
		{"each parent has its own numbers", map[string]int{"p": 0, "p->4": 0, "q": 0, "q->0": 0}, map[string]int{"p": 5, "p->4": 0, "q": 1, "q->0": 0}},
		{"already set", map[string]int{"p": 2, "p->0": 0, "p->1": 0}, map[string]int{"p": 2, "p->0": 0, "p->1": 0}},
		{"not a number", map[string]int{"p": 0, "p->x": 0}, map[string]int{"p": 0, "p->x": 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRun[MyOverallContext, MyJobContext]("run", MyOverallContext{})
			for id, nextKick := range tc.jobs {
				r.UpdateJob(Job[MyJobContext]{Id: id, State: TRIGGER_STATE_NEW, NextKick: nextKick})
			}
			r.patchNextKickCounts()
			got := map[string]int{}
			for id, j := range r.Jobs {
				got[id] = j.NextKick
			}
			assert.Equal(t, tc.want, got)
		})
	}
}
