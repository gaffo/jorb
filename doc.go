// Package jorb is a single-machine batch and workflow engine for Go: a state
// machine over many jobs, with per-state concurrency, per-state rate limits
// (fixed or adaptive AIMD), per-attempt timeouts, fan-out, and checkpointing
// so a run can be stopped and resumed. It needs no queue, broker, or cluster.
//
// Typical uses are large batches of rate-limited work on one box: thousands of
// LLM or other API calls that must back off on HTTP 429, crawls, migrations,
// and fleet-wide code changes (check out, edit, build, open a review).
//
// # Model
//
// A [Run] holds every [Job] and an overall context (OC) shared by all jobs.
// Each Job carries its own job context (JC) and the name of its current state.
// A [State] matches jobs by TriggerState and runs Exec on them with up to
// Concurrency workers, waiting on RateLimit before each call. Exec returns the
// updated JC, the next state (the same state means retry), optional
// [KickRequest] values that spawn child jobs, and an error that is recorded on
// the job. Terminal states never run; [Processor.Exec] returns once every job
// is in a terminal state. The application context (AC) carries clients and
// other things that are not persisted.
//
// # Rate limiting
//
// Set State.RateLimit to a *rate.Limiter for a fixed rate, or to an
// [AIMDRateLimiter] to adapt: return a [RateLimitError] from Exec when the
// downstream service pushes back and the limiter halves its rate, then climbs
// back by one request per second per second while calls succeed.
//
// # Persistence
//
// [NewJsonSerializer] restores the last run from disk, appends each job update
// to a JSONL file, and writes full checkpoints along the way, so killing the
// process loses little work. Use [NilSerializer] when you do not need to resume.
//
// # When not to use jorb
//
// jorb runs in one process. If work must be spread across machines, survive
// the loss of the host, or be triggered by other services, use a durable
// queue or workflow system (River, Asynq, Temporal) instead.
package jorb
