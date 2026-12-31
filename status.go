// StatusListener, which a program can use to show how a run is going.

package jorb

// StatusListener is an interface that defines a method for receiving status updates.
// It is used by the processor to notify interested parties about the current status
// of job processing.
type StatusListener interface {
	// StatusUpdate is called by the processor to provide an update on the current
	// status of job processing. The `status` parameter is a slice of StatusCount
	// instances, where each instance represents the count of jobs in a particular state.
	//
	// The status counts are sorted by state name.
	StatusUpdate(status []StatusCount)
}

// NilStatusListener is a [StatusListener] that ignores all updates. Passing nil to [NewProcessor] does the same.
type NilStatusListener struct {
}

// StatusUpdate does nothing.
func (n NilStatusListener) StatusUpdate(status []StatusCount) {
}

var _ StatusListener = &NilStatusListener{}
