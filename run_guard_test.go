// Tests that jobs can only be added while a run is executing by kicking them.

package jorb

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRun_AddJobPanicsDuringExecButKicksWork(t *testing.T) {
	t.Parallel()

	r := NewRun[MyOverallContext, MyJobContext]("guard", MyOverallContext{})
	r.AddJob(MyJobContext{})

	states := []State[MyAppContext, MyOverallContext, MyJobContext]{
		{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  1,
			Exec: func(ctx context.Context, ac MyAppContext, oc MyOverallContext, jc MyJobContext) (MyJobContext, string, []KickRequest[MyJobContext], error) {
				assert.PanicsWithValue(t, addJobDuringRunMessage, func() { r.AddJob(jc) })
				assert.PanicsWithValue(t, addJobDuringRunMessage, func() { r.addJobWithState(jc, "child") })
				return jc, STATE_DONE, []KickRequest[MyJobContext]{{C: jc, State: "child"}, {C: jc, State: "child"}}, nil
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
	exec := func() {
		p, err := NewProcessor(MyAppContext{}, states, &NilSerializer[MyOverallContext, MyJobContext]{}, nil)
		require.NoError(t, err)
		require.NoError(t, p.Exec(context.Background(), r))
	}

	exec()
	require.Len(t, r.Jobs, 3)

	r.AddJob(MyJobContext{})
	require.Len(t, r.Jobs, 4, "adding between runs is allowed")
	exec()
	require.Len(t, r.Jobs, 6)
}
