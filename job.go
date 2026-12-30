package jorb

import "time"

// cloneStateErrorsMap copies a job's StateErrors, so that a worker can add errors without changing the map that
// the run still holds. A nil map gives an empty one.
func cloneStateErrorsMap(m map[string][]string) map[string][]string {
	if m == nil {
		return map[string][]string{}
	}
	out := make(map[string][]string, len(m))
	for k, v := range m {
		s := make([]string, len(v))
		copy(s, v)
		out[k] = s
	}
	return out
}

// Job represents the current processing state of any job
type Job[JC any] struct {
	Id          string              // Id is a unique identifier for the job
	C           JC                  // C holds the job specific context
	State       string              // State represents the current processing state of the job
	StateErrors map[string][]string // StateErrors is a map of errors that occurred in the current state
	LastUpdate  *time.Time          // The last time this job was fetched
	NextKick    int                 `json:",omitempty"` // The number of the next subtask. Stored for consistent numbering
}

// UpdateLastEvent returns a copy of the job with LastUpdate set to now. The job it is called on doesn't change.
func (j Job[JC]) UpdateLastEvent() Job[JC] {
	// Removes the monotonic clock portion of the timestamp which is only useful for measuring time
	// https://pkg.go.dev/time#hdr-Monotonic_Clocks
	// The monotonic clock information will not be marshalled, and thus cause tests which Marshal / Unmarshal job state
	// and expect the results to be the same to fail.
	t := time.Now().Truncate(time.Millisecond)
	j.LastUpdate = &t
	return j
}
