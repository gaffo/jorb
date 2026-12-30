package jorb

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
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

	// encoded holds the JSON of every job, made while no Exec was running it. A full write uses this, because Exec may
	// be changing the job itself, and reading it then could crash or save half a change. It is nil if the run didn't
	// come from a [JsonSerializer]. Guarded by m.
	encoded map[string]json.RawMessage
}

const addJobDuringRunMessage = "jorb: AddJob called while the run is executing; return a KickRequest from Exec instead"

func (r *Run[OC, JC]) setRunning(running bool) {
	r.m.Lock()
	defer r.m.Unlock()
	r.running = running
}

// startRunning marks the run as executing. Before that it turns every job into JSON, which is not safe any more once an
// Exec is running.
func (r *Run[OC, JC]) startRunning() error {
	r.m.Lock()
	defer r.m.Unlock()
	if r.encoded != nil {
		if err := r.encodeJobs(); err != nil {
			return err
		}
	}
	r.running = true
	return nil
}

// encodeJobs turns every job into JSON as it is now. The caller must hold m, and no Exec may be running.
func (r *Run[OC, JC]) encodeJobs() error {
	encoded := make(map[string]json.RawMessage, len(r.Jobs))
	for id, job := range r.Jobs {
		data, err := encodeJob(job)
		if err != nil {
			return err
		}
		encoded[id] = data
	}
	r.encoded = encoded
	return nil
}

// NewRun creates a new Run instance with the given name and overall context
//
// Use the overall context to store any state that all of the jobs will want access to instead of
// storing it in the specific JobContexts
//
// To save the run with a [JsonSerializer], use the run that [NewJsonSerializer] returns instead.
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

// generateJobID returns a random ID of 8 hex digits. In a large run two jobs can get the same one, so the caller
// has to check that it is free.
func generateJobID() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		// Fallback to timestamp-based ID if crypto/rand fails
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return fmt.Sprintf("%08x", uint32(b[0])<<24|uint32(b[1])<<16|uint32(b[2])<<8|uint32(b[3]))
}

// Init sets LastUpdate to now on every job that has none. It is called when a run is created or loaded.
func (r *Run[OC, JC]) Init() {
	r.m.Lock()
	defer r.m.Unlock()

	for id, j := range r.Jobs {
		if j.LastUpdate == nil {
			r.Jobs[id] = j.UpdateLastEvent()
		}
	}
}

// UpdateJob adds the job to the run, or replaces the one with the same ID, and sets its LastUpdate to now.
// It only changes the run in memory; saving it is up to the caller.
func (r *Run[OC, JC]) UpdateJob(j Job[JC]) {
	r.updateJobs([]Job[JC]{j})
}

// updateJobs does the same as UpdateJob for several jobs at once, such as a job and its kicks. It also sets LastUpdate
// in the given list, because the caller saves the jobs from there.
func (r *Run[OC, JC]) updateJobs(jobs []Job[JC]) {
	r.m.Lock()
	defer r.m.Unlock()

	for i, j := range jobs {
		jobs[i] = j.UpdateLastEvent()
		r.Jobs[j.Id] = jobs[i]
	}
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

// patchNextKickCounts makes sure that each job's NextKick is higher than the numbers of the jobs it already kicked, so
// that new kicks don't replace them. Jobs saved by v0.0.18 have no NextKick.
func (r *Run[OC, JC]) patchNextKickCounts() {
	r.m.Lock()
	defer r.m.Unlock()

	next := map[string]int{} // by parent ID
	for id := range r.Jobs {
		i := strings.LastIndex(id, "->")
		if i < 0 {
			continue // not a kicked job
		}
		if n, err := strconv.Atoi(id[i+len("->"):]); err == nil {
			next[id[:i]] = max(next[id[:i]], n+1)
		}
	}
	for id, job := range r.Jobs {
		job.NextKick = max(job.NextKick, next[id])
		r.Jobs[id] = job
	}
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
