package jorb

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"runtime/pprof"
	"sort"
	"sync"
	"time"
)

const (
	TRIGGER_STATE_NEW = "new"
)

// RateLimiter is an interface for rate limiting
type RateLimiter interface {
	Wait(ctx context.Context) error
}

// Timeout caps the wall-clock duration of a single Exec invocation for a State.
// When the deadline expires the worker routes the job to FailState and records
// a "timed out after <duration>" entry in the job's StateErrors. The timeout
// applies per attempt; a state that re-enqueues itself for retry receives a
// fresh window on each invocation. Outer cancellation of the Processor's
// context propagates as the original error and does not get reclassified as a
// timeout. A nil Timeout (default) disables the deadline. Setting Timeout on a
// terminal State is permitted but inert: terminal states never invoke Exec, so
// the deadline never fires. Set on State.Timeout.
type Timeout struct {
	// Duration is the deadline applied to each Exec call. Must be positive.
	Duration time.Duration
	// FailState is the state to transition the job into when the deadline
	// expires. Must be a registered state in the Processor's state set.
	FailState string
}

// State represents a state in a state machine for job processing.
// It defines the behavior and configuration for a particular state.
type State[AC any, OC any, JC any] struct {
	// TriggerState is the string identifier for this state.
	TriggerState string

	// Exec is a function that executes the logic for jobs in this state.
	// It takes the application context (AC), overall context (OC), and job context (JC) as input,
	// and returns the updated job context (JC), the next state string,
	// a slice of kick requests ([]KickRequest[JC]) for triggering other jobs,
	// and an error (if any).
	Exec func(ctx context.Context, ac AC, oc OC, jc JC) (JC, string, []KickRequest[JC], error)

	// Terminal indicates whether this state is a terminal state,
	// meaning that no further state transitions should occur after reaching this state.
	Terminal bool

	// Concurrency specifies the maximum number of concurrent executions allowed for this state.
	Concurrency int

	// RateLimit is an optional rate limiter for controlling the execution rate of this state. Useful when calling rate limited apis.
	RateLimit RateLimiter

	// Timeout optionally bounds how long a single Exec invocation may run.
	// When nil (default) Exec runs without a deadline. When non-nil the
	// processor wraps the per-job context with WithTimeout(Duration) and
	// routes the job to FailState if the deadline expires. See [Timeout].
	Timeout *Timeout
}

// KickRequest struct is a job context with a requested state that the
// framework will expand into an actual job
type KickRequest[JC any] struct {
	C     JC
	State string
}

type StatusCount struct {
	State     string
	Completed int
	Executing int
	Waiting   int
	Terminal  bool
}

type stateStorage[AC any, OC any, JC any] struct {
	// This is fine for package-internal use cases to directly iterate over
	states []State[AC, OC, JC]

	// These shouldn't be used outside stateStorage's methods
	stateMap            map[string]State[AC, OC, JC]
	stateStatusMap      map[string]*StatusCount
	stateWaitingJobsMap map[string][]Job[JC]
	stateChan           map[string]chan Job[JC]
	sortedStateNames    []string
}

func newStateStorageFromStates[AC any, OC any, JC any](states []State[AC, OC, JC]) stateStorage[AC, OC, JC] {
	st := stateStorage[AC, OC, JC]{
		states:              states,
		stateMap:            map[string]State[AC, OC, JC]{},
		stateStatusMap:      map[string]*StatusCount{},
		stateWaitingJobsMap: map[string][]Job[JC]{},
		stateChan:           map[string]chan Job[JC]{},
		sortedStateNames:    []string{},
	}

	for _, s := range states {
		stateName := s.TriggerState

		st.sortedStateNames = append(st.sortedStateNames, stateName)
		st.stateMap[stateName] = s
		st.stateStatusMap[stateName] = &StatusCount{
			State:    stateName,
			Terminal: s.Terminal,
		}
		bufSize := s.Concurrency
		if bufSize < 0 {
			bufSize = 0
		}
		st.stateChan[stateName] = make(chan Job[JC], bufSize)
	}

	sort.Strings(st.sortedStateNames)

	return st
}

func (s stateStorage[AC, OC, JC]) getJobChannelForState(stateName string) chan Job[JC] {
	return s.stateChan[stateName]
}

func (s stateStorage[AC, OC, JC]) closeJobChannelForState(stateName string) {
	close(s.stateChan[stateName])
}

func (s stateStorage[AC, OC, JC]) validate() error {
	for _, state := range s.states {
		if state.Terminal {
			if state.Concurrency < 0 {
				return fmt.Errorf("terminal state %s has negative concurrency", state.TriggerState)
			}
		} else {
			if state.Concurrency < 1 {
				return fmt.Errorf("non-terminal state %s has non-positive concurrency", state.TriggerState)
			}
			if state.Exec == nil {
				return fmt.Errorf("non-terminal state %s but has no Exec function", state.TriggerState)
			}
		}
		if state.Timeout != nil {
			if state.Timeout.Duration <= 0 {
				return fmt.Errorf("state %s: Timeout.Duration must be positive, got %s", state.TriggerState, state.Timeout.Duration)
			}
			if state.Timeout.FailState == "" {
				return fmt.Errorf("state %s: Timeout requires a FailState", state.TriggerState)
			}
			if _, ok := s.stateMap[state.Timeout.FailState]; !ok {
				return fmt.Errorf("state %s: Timeout.FailState %q is not a registered state", state.TriggerState, state.Timeout.FailState)
			}
		}
	}

	return nil
}

func (s stateStorage[AC, OC, JC]) runJob(job Job[JC]) {
	s.stateStatusMap[job.State].Executing += 1
	s.stateChan[job.State] <- job
}

func (s stateStorage[AC, OC, JC]) queueJob(job Job[JC]) {
	s.stateStatusMap[job.State].Waiting += 1
	// First in, first out, so jobs that come later only get processed after already waiting jobs.
	s.stateWaitingJobsMap[job.State] = append(s.stateWaitingJobsMap[job.State], job)
}

func (s stateStorage[AC, OC, JC]) completeJob(job Job[JC]) {
	s.stateStatusMap[job.State].Completed += 1
}

func (s stateStorage[AC, OC, JC]) processJob(job Job[JC]) {
	if s.isTerminal(job) {
		s.completeJob(job)
		return
	}

	if s.canRunJobForState(job.State) {
		s.runJob(job)
		return
	}

	s.queueJob(job)
}

func (s stateStorage[AC, OC, JC]) isTerminal(job Job[JC]) bool {
	return s.stateMap[job.State].Terminal
}

func (s stateStorage[AC, OC, JC]) allJobsAreTerminal(r *Run[OC, JC]) bool {
	for _, job := range r.Jobs {
		if !s.isTerminal(job) {
			return false
		}
	}
	return true
}

func (s stateStorage[AC, OC, JC]) runNextWaitingJob(state string) {
	// One less job is executing for the prior state
	s.stateStatusMap[state].Executing -= 1

	// There are no waiting jobs for the state, so we have nothing to queue
	if len(s.stateWaitingJobsMap[state]) == 0 {
		return
	}

	waiting := s.stateWaitingJobsMap[state]
	job := waiting[0]
	waiting[0] = Job[JC]{} // free the job's memory; waiting[1:] alone would keep it
	s.stateWaitingJobsMap[state] = waiting[1:]
	s.stateStatusMap[job.State].Waiting -= 1

	s.runJob(job)
}

func (s stateStorage[AC, OC, JC]) canRunJobForState(state string) bool {
	return s.stateStatusMap[state].Executing < s.stateMap[state].Concurrency
}

func (s stateStorage[AC, OC, JC]) hasExecutingJobs() bool {
	for _, value := range s.stateStatusMap {
		if value.Executing > 0 {
			return true
		}
	}

	return false
}

func (s stateStorage[AC, OC, JC]) getStatusCounts() []StatusCount {
	ret := make([]StatusCount, 0)
	for _, name := range s.sortedStateNames {
		ret = append(ret, *s.stateStatusMap[name])
	}
	return ret
}

// Processor executes a job
type Processor[AC any, OC any, JC any] struct {
	appContext     AC
	serializer     Serializer[OC, JC]
	stateStorage   stateStorage[AC, OC, JC]
	statusListener StatusListener
	returnChan     chan Return[JC]
	wg             sync.WaitGroup
}

// Return is a struct that contains a job and a list of kick requests
// that is used for returning job updates to the system
type Return[JC any] struct {
	PriorState   string
	Job          Job[JC]
	KickRequests []KickRequest[JC]
}

func NewProcessor[AC any, OC any, JC any](ac AC, states []State[AC, OC, JC], serializer Serializer[OC, JC], statusListener StatusListener) (*Processor[AC, OC, JC], error) {
	p := &Processor[AC, OC, JC]{
		appContext:     ac,
		stateStorage:   newStateStorageFromStates(states),
		serializer:     serializer,
		statusListener: statusListener,
	}

	if err := p.stateStorage.validate(); err != nil {
		return nil, err
	}

	return p, nil
}

func (p *Processor[AC, OC, JC]) init() {
	if p.serializer == nil {
		p.serializer = &NilSerializer[OC, JC]{}
	}
	if p.statusListener == nil {
		p.statusListener = &NilStatusListener{}
	}

	p.returnChan = make(chan Return[JC], 256)
}

// Exec this big work function, this does all the crunching
func (p *Processor[AC, OC, JC]) Exec(ctx context.Context, r *Run[OC, JC]) error {
	p.init()

	r.setRunning(true)
	defer r.setRunning(false)

	if p.stateStorage.allJobsAreTerminal(r) {
		// Send one status update so that if there are listeners they can render the correct values
		for _, job := range r.Jobs {
			p.stateStorage.completeJob(job)
		}
		p.statusListener.StatusUpdate(p.stateStorage.getStatusCounts())
		slog.Info("AllJobsTerminal")
		return nil
	}

	// create the workers
	for _, s := range p.stateStorage.states {
		// Terminal states don't need to recieve jobs, they're just done
		if s.Terminal {
			continue
		}

		p.execFunc(ctx, s, r.Overall, &p.wg)
	}

	pprof.Do(ctx, pprof.Labels("type", "main"), func(ctx context.Context) {
		p.wg.Add(1)
		go p.process(ctx, r, &p.wg)
	})

	p.wg.Wait()
	return ctx.Err()
}

func (p *Processor[AC, OC, JC]) process(ctx context.Context, r *Run[OC, JC], wg *sync.WaitGroup) {
	defer func() {
		p.shutdown()
		wg.Done()
	}()

	// Enqueue the jobs to start. The run keeps a copy of each, see storeCopies.
	jobs := make([]Job[JC], 0, len(r.Jobs))
	r.m.Lock()
	for id, job := range r.Jobs {
		jobs = append(jobs, job)
		job.C = cloneContext(job.C)
		r.Jobs[id] = job
	}
	r.m.Unlock()
	for _, job := range jobs {
		p.stateStorage.processJob(job)
	}

	// Send the initial status update with the state of all the jobs
	p.updateStatus()

	for {
		select {
		case <-ctx.Done():
			return
		case completedJob := <-p.returnChan:
			needsStatusUpdate := p.handleReturn(r, completedJob)

			// Drain buffered completions without blocking
		drain:
			for {
				select {
				case extra := <-p.returnChan:
					if p.handleReturn(r, extra) {
						needsStatusUpdate = true
					}
				default:
					break drain
				}
			}

			if needsStatusUpdate {
				p.updateStatus()
			}

			if p.stateStorage.allJobsAreTerminal(r) && !p.stateStorage.hasExecutingJobs() {
				return
			}
		}
	}
}

// handleReturn processes one finished Exec call. It starts the next job waiting on the state that just
// freed up, stores the job's new state along with any jobs it kicked, saves them, and queues them all for
// their next states. It reports whether the status counts changed.
//
// A job and its kicks must be stored and saved together. A job that is saved as done never runs again, so
// if it were saved without its kicks, nothing would ever create them.
//
// The process exits if saving fails, because carrying on would do work that a restart could not recover.
func (p *Processor[AC, OC, JC]) handleReturn(r *Run[OC, JC], completedJob Return[JC]) bool {
	p.stateStorage.runNextWaitingJob(completedJob.PriorState)

	// Kicked jobs are named after their parent and position, so a parent that runs again after a crash adds no
	// duplicate entries to the run, but kicks that were already saved can run as well as the new ones.
	kicked := make([]Job[JC], 0, len(completedJob.KickRequests)+1)
	for idx, kickRequest := range completedJob.KickRequests {
		kicked = append(kicked, Job[JC]{
			Id:          fmt.Sprintf("%s->%d", completedJob.Job.Id, idx),
			C:           kickRequest.C,
			State:       kickRequest.State,
			StateErrors: map[string][]string{},
		})
	}
	// The parent goes last because a crash can cut the log short. If any kick is missing, so is the parent's
	// new state, and on restart the parent runs again and kicks them all.
	updated := append(kicked, completedJob.Job)

	storeCopies(r, updated)
	// Save before dispatching, so no step starts from an update that a crash could undo.
	if err := p.serializer.JobUpdate(updated...); err != nil {
		log.Fatalf("Error serializing, aborting now to not lose work: %v", err)
	}
	p.stateStorage.processJob(completedJob.Job)
	for _, job := range kicked {
		p.stateStorage.processJob(job)
	}

	return completedJob.PriorState != completedJob.Job.State || len(completedJob.KickRequests) > 0
}

// storeCopies puts copies of jobs in the run, all at once. Exec keeps working on the originals, so a full
// write can read the run while Exec is changing a job.
func storeCopies[OC, JC any](r *Run[OC, JC], jobs []Job[JC]) {
	copies := make([]Job[JC], len(jobs))
	for i, job := range jobs {
		job.C = cloneContext(job.C)
		copies[i] = job
	}
	r.updateJobs(copies)
}

func (p *Processor[AC, OC, JC]) updateStatus() {
	p.statusListener.StatusUpdate(p.stateStorage.getStatusCounts())
}

func (p *Processor[AC, OC, JC]) shutdown() {
	// close all of the channels
	for _, state := range p.stateStorage.states {
		p.stateStorage.closeJobChannelForState(state.TriggerState)
	}
	// close ourselves down
	close(p.returnChan)
}

type StateExec[AC any, OC any, JC any] struct {
	ctx        context.Context
	ac         AC
	oc         OC
	state      State[AC, OC, JC]
	jobChan    <-chan Job[JC]
	returnChan chan<- Return[JC]
	i          int
	wg         *sync.WaitGroup
}

func (s *StateExec[AC, OC, JC]) Run() {
	slog.Info("Starting worker", "worker", s.i, "state", s.state.TriggerState)
	defer func() {
		s.wg.Done()
		slog.Info("Stopped worker", "worker", s.i, "state", s.state.TriggerState)
	}()

	for {
		select {
		case <-s.ctx.Done():
			return
		case j, more := <-s.jobChan:
			if !more {
				return
			}
			rtn := s.executeOne(j)
			slog.Info("Returning job", "job", rtn.Job.Id, "newState", rtn.Job.State)
			if s.ctx.Err() != nil {
				return
			}
			s.returnChan <- rtn
			slog.Info("Returned job", "job", rtn.Job.Id, "newState", rtn.Job.State)
		}
	}
}

// executeOne handles one job end-to-end: rate-limit gate, deadline-wrapped
// Exec, and result classification (timeout / error / success). The returned
// Return is ready to send on the processor's return channel.
func (s *StateExec[AC, OC, JC]) executeOne(j Job[JC]) Return[JC] {
	// Job is passed by value but StateErrors is a map: clone so we don't race
	// persistence reading r.Jobs.
	j.StateErrors = cloneStateErrorsMap(j.StateErrors)

	s.applyRateLimit(j.Id)

	priorState := j.State
	rtn := Return[JC]{PriorState: priorState}
	slog.Info("Executing job", "job", j.Id, "state", s.state.TriggerState)

	execCtx, cancel := s.deriveExecContext()
	var err error
	j.C, j.State, rtn.KickRequests, err = s.state.Exec(execCtx, s.ac, s.oc, j.C)
	cancel()

	s.classifyResult(&j, err, priorState, len(rtn.KickRequests))
	rtn.Job = j
	return rtn
}

// applyRateLimit blocks on the configured rate limiter, if any, until a token
// is available. Logs the unblock event for traceability when a limiter is set.
// No-op when RateLimit is nil.
func (s *StateExec[AC, OC, JC]) applyRateLimit(jobID string) {
	if s.state.RateLimit == nil {
		return
	}
	s.state.RateLimit.Wait(s.ctx)
	slog.Info("LimiterAllowed", "worker", s.i, "state", s.state.TriggerState, "job", jobID)
}

// deriveExecContext returns the context to pass to Exec along with a cancel
// function the caller MUST call. When Timeout is configured the context carries
// a deadline; otherwise the worker context is returned with a no-op cancel so
// callers can always invoke cancel without a nil check.
func (s *StateExec[AC, OC, JC]) deriveExecContext() (context.Context, context.CancelFunc) {
	if s.state.Timeout == nil {
		return s.ctx, func() {}
	}
	return context.WithTimeout(s.ctx, s.state.Timeout.Duration)
}

// classifyResult mutates j in place based on the outcome of Exec: a deadline
// expiry triggers a Timeout-driven transition to FailState, a generic error is
// recorded against priorState (with optional AIMD backoff), and a success
// triggers AIMD additive-increase. priorState is the state Exec was invoked
// from; kickCount is included in slog metadata.
func (s *StateExec[AC, OC, JC]) classifyResult(j *Job[JC], err error, priorState string, kickCount int) {
	// Distinguish our deadline from outer cancellation: only reclassify when
	// the parent context is still healthy. Otherwise the user killed the run
	// and the original error should propagate.
	if s.state.Timeout != nil && errors.Is(err, context.DeadlineExceeded) && s.ctx.Err() == nil {
		j.StateErrors[priorState] = append(j.StateErrors[priorState],
			fmt.Sprintf("timed out after %s", s.state.Timeout.Duration))
		j.State = s.state.Timeout.FailState
		slog.Info("Execution timed out", "job", j.Id, "state", s.state.TriggerState, "newState", j.State, "duration", s.state.Timeout.Duration)
		return
	}
	if err != nil {
		j.StateErrors[priorState] = append(j.StateErrors[priorState], err.Error())
		s.applyRateLimitErrorBackoff(err)
		slog.Info("Execution complete", "job", j.Id, "state", s.state.TriggerState, "newState", j.State, "error", err, "kickRequests", kickCount)
		return
	}
	s.applyRateLimitSuccess()
	slog.Info("Execution complete", "job", j.Id, "state", s.state.TriggerState, "newState", j.State, "kickRequests", kickCount)
}

// applyRateLimitErrorBackoff applies an AIMD multiplicative-decrease step when
// err is a RateLimitError and the configured limiter implements
// BackoffRateLimiter. When a RateLimitError surfaces against a non-adaptive
// limiter the signal is logged at debug since it has no actionable target.
func (s *StateExec[AC, OC, JC]) applyRateLimitErrorBackoff(err error) {
	if !IsRateLimitError(err) {
		return
	}
	if backoff, ok := s.state.RateLimit.(BackoffRateLimiter); ok {
		backoff.Backoff()
		return
	}
	if s.state.RateLimit != nil {
		slog.Debug("RateLimitError but RateLimit does not implement BackoffRateLimiter; adaptive backoff skipped",
			"state", s.state.TriggerState)
	}
}

// applyRateLimitSuccess applies an AIMD additive-increase step on a successful
// Exec when the limiter is adaptive. No-op for non-adaptive or absent limiters.
func (s *StateExec[AC, OC, JC]) applyRateLimitSuccess() {
	if backoff, ok := s.state.RateLimit.(BackoffRateLimiter); ok {
		backoff.OnSuccess()
	}
}

func (p *Processor[AC, OC, JC]) execFunc(ctx context.Context, state State[AC, OC, JC], overallContext OC, wg *sync.WaitGroup) {
	// Make workers for each, they just process and fire back to the central channel
	for i := 0; i < state.Concurrency; i++ {
		p.wg.Add(1)
		stateExec := StateExec[AC, OC, JC]{
			ctx:        ctx,
			ac:         p.appContext,
			oc:         overallContext,
			state:      state,
			jobChan:    p.stateStorage.getJobChannelForState(state.TriggerState),
			returnChan: p.returnChan,
			i:          i,
			wg:         wg,
		}

		pprof.Do(ctx, pprof.Labels("type", "worker", "state", state.TriggerState, "id", fmt.Sprintf("%d", i)), func(ctx context.Context) {
			go stateExec.Run()
		})
	}
}
