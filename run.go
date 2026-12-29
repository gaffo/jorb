package jorb

import (
	"crypto/rand"
	"fmt"
	"log/slog"
	"reflect"
	"sync"
	"time"
)

// Run is basically the overall state of a given run (batch) in the processing framework
// it's meant to be re-entrant, eg if you kill the processor and you have a serializaer, you can
// restart using it at any time
type Run[OC any, JC any] struct {
	Name    string             // Name of the run
	Jobs    map[string]Job[JC] // Map of jobs, where keys are job ids and values are Job states
	Overall OC                 // Overall overall state that is usful to all jobs, basically context for the overall batch
	m       sync.Mutex         // Mutex used for indexing operations
	running bool               // True while a Processor is executing this run; guarded by m
}

const addJobDuringRunMessage = "jorb: AddJob called while the run is executing; return a KickRequest from Exec instead"

func (r *Run[OC, JC]) setRunning(running bool) {
	r.m.Lock()
	defer r.m.Unlock()
	r.running = running
}

// NewRun creates a new Run instance with the given name and overall context
//
// Use the overall context to store any state that all of the jobs will want access to instead of
// storing it in the specific JobContexts
func NewRun[OC any, JC any](name string, oc OC) *Run[OC, JC] {
	r := &Run[OC, JC]{
		Name:    name,
		Jobs:    map[string]Job[JC]{},
		Overall: oc,
		m:       sync.Mutex{},
	}
	r.Init()
	return r
}

// generateJobID generates a short UUID-like identifier (8 chars hex).
// Uses crypto/rand for randomness to avoid collisions.
func generateJobID() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		// Fallback to timestamp-based ID if crypto/rand fails
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return fmt.Sprintf("%08x", uint32(b[0])<<24|uint32(b[1])<<16|uint32(b[2])<<8|uint32(b[3]))
}

func (r *Run[OC, JC]) Init() {
	r.m.Lock()
	defer r.m.Unlock()

	for _, j := range r.Jobs {
		// if it doesn't have a last event, give it one
		if j.LastUpdate == nil {
			j.UpdateLastEvent()
		}
	}
}

func (r *Run[OC, JC]) UpdateJob(j Job[JC]) {
	r.m.Lock()
	defer r.m.Unlock()

	r.Jobs[j.Id] = j.UpdateLastEvent()
}

// addJobWithState adds a job in the given state. It lets tests try a single step without running the ones
// before it.
func (r *Run[OC, JC]) addJobWithState(jc JC, state string) {
	r.m.Lock()
	defer r.m.Unlock()

	if r.running {
		panic(addJobDuringRunMessage)
	}

	id := generateJobID()
	// Ensure uniqueness (extremely unlikely to collide, but handle it)
	for {
		if _, exists := r.Jobs[id]; !exists {
			break
		}
		id = generateJobID()
	}
	
	j := Job[JC]{
		Id:          id,
		C:           jc,
		State:       state,
		StateErrors: map[string][]string{},
	}

	slog.Debug("AddJob", "run", r.Name, "job", j, "totalJobs", len(r.Jobs))
	r.Jobs[id] = j.UpdateLastEvent()
}

// AddJob adds a job to the run, with a new ID and jc as its job context. The job starts in
// [TRIGGER_STATE_NEW].
//
// Add all jobs before calling [Processor.Exec]. AddJob panics while the run is executing. To start a job from
// inside a state's Exec, or in another state, return a [KickRequest].
func (r *Run[OC, JC]) AddJob(jc JC) {
	r.addJobWithState(jc, TRIGGER_STATE_NEW)
}

// IsEmpty reports whether the run has no jobs. After [NewJsonSerializer] that means there is no saved run to
// resume, so the program should add its jobs.
func (r *Run[OC, JC]) IsEmpty() bool {
	r.m.Lock()
	defer r.m.Unlock()

	return len(r.Jobs) == 0
}

func (r *Run[OC, JC]) Equal(r2 *Run[OC, JC]) bool {
	if r.Name != r2.Name {
		return false
	}

	if len(r.Jobs) != len(r2.Jobs) {
		return false
	}

	for rKey, rValue := range r.Jobs {
		r2Value, ok := r2.Jobs[rKey]
		if !ok {
			return false
		}

		if rValue.Id != r2Value.Id {
			return false
		}

		if !reflect.DeepEqual(rValue.C, r2Value.C) {
			return false
		}

		if rValue.State != r2Value.State {
			return false
		}

		if !reflect.DeepEqual(rValue.StateErrors, r2Value.StateErrors) {
			return false
		}

		if rValue.LastUpdate == nil && r2Value.LastUpdate == nil {
			continue
		}

		if (rValue.LastUpdate == nil && r2Value.LastUpdate != nil) || (rValue.LastUpdate != nil && r2Value.LastUpdate == nil) {
			return false
		}

		timeDiff := rValue.LastUpdate.Sub(*r2Value.LastUpdate)
		if timeDiff > 0 {
			if timeDiff > time.Millisecond {
				return false
			}
		} else {
			if timeDiff < -time.Millisecond {
				return false
			}
		}
	}

	return true
}
