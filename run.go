package jorb

import (
	"crypto/rand"
	"encoding/json"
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

	// encoded holds the JSON of every job as it was last saved, so the state file can be written without reading
	// jobs that are running. It is nil for a run that didn't come from a [JsonSerializer]. Guarded by m.
	encoded map[string]json.RawMessage
}

const addJobDuringRunMessage = "jorb: AddJob/AddJobWithState called while the run is executing; return a KickRequest from Exec instead"

func (r *Run[OC, JC]) setRunning(running bool) {
	r.m.Lock()
	defer r.m.Unlock()
	r.running = running
}

// startRunning marks the run as executing. It first encodes the jobs, because once they run they can't be read
// safely, and the ones added with AddJob have not been saved yet.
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

// encodeJobs encodes every job as it is now. The caller must hold m, and no job may be running.
func (r *Run[OC, JC]) encodeJobs() error {
	encoded := make(map[string]json.RawMessage, len(r.Jobs))
	for id, job := range r.Jobs {
		data, err := encodeJSON(job)
		if err != nil {
			return fmt.Errorf("encode job %s: %w", id, err)
		}
		encoded[id] = data
	}
	r.encoded = encoded
	return nil
}

// keepEncoded stores the JSON of jobs that were just saved, all at once.
func (r *Run[OC, JC]) keepEncoded(jobs []Job[JC], encoded []json.RawMessage) error {
	r.m.Lock()
	defer r.m.Unlock()
	if r.encoded == nil {
		// The program replaced the whole run, as in *run = *NewRun(...), so the other jobs were not encoded yet.
		if err := r.encodeJobs(); err != nil {
			return err
		}
	}
	for i, job := range jobs {
		r.encoded[job.Id] = encoded[i]
	}
	return nil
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

// UpdateJob adds the job to the run, or replaces the one with the same ID, and sets its LastUpdate to now.
// It only changes the run in memory; saving it is up to the caller.
func (r *Run[OC, JC]) UpdateJob(j Job[JC]) {
	r.updateJobs([]Job[JC]{j})
}

// updateJobs does the same as UpdateJob for several jobs that belong together, such as a job and its kicks.
// It also sets LastUpdate in the list itself, so the caller saves the same time that is in the run.
func (r *Run[OC, JC]) updateJobs(jobs []Job[JC]) {
	r.m.Lock()
	defer r.m.Unlock()

	for i, j := range jobs {
		jobs[i] = j.UpdateLastEvent()
		r.Jobs[j.Id] = jobs[i]
	}
}

// AddJobWithState adds a job in the given state. Call it before [Processor.Exec]; it panics while the
// run is executing. To add jobs from inside a state's Exec, return a [KickRequest].
func (r *Run[OC, JC]) AddJobWithState(jc JC, state string) {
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

// AddJob adds a job in [TRIGGER_STATE_NEW]. Like [Run.AddJobWithState], it panics while the run is executing.
func (r *Run[OC, JC]) AddJob(jc JC) {
	r.AddJobWithState(jc, TRIGGER_STATE_NEW)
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
