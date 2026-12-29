package jorb

// Serializer is how [Processor] records job updates between checkpoints. [JsonSerializer] implements it
// with append-only JSONL; checkpoints are scheduled internally (see [JsonSerializer.CheckpointSync] for a synchronous flush).
type Serializer[OC any, JC any] interface {
	// JobUpdate saves the current state of one or more jobs. The processor calls it each time a job finishes
	// a state, passing the jobs it kicked followed by the job itself.
	//
	// Jobs must be saved in the order given. If saving is interrupted, a later job must not be kept without
	// the earlier ones, otherwise a job could be restored as done with its kicks missing.
	//
	// An error means the update may not have been saved, and the processor exits when it gets one.
	JobUpdate(jobs ...Job[JC]) error
	Deserialize() (*Run[OC, JC], error)
}

// NilSerializer is a no-op [Serializer]: it does not persist to disk.
type NilSerializer[OC any, JC any] struct{}

// JobUpdate does nothing and never fails.
func (n *NilSerializer[OC, JC]) JobUpdate(jobs ...Job[JC]) error {
	return nil
}

func (n *NilSerializer[OC, JC]) Deserialize() (*Run[OC, JC], error) {
	panic("not implemented, shouldn't be called")
}

var _ Serializer[any, any] = (*NilSerializer[any, any])(nil)
