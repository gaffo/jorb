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
