/*
Package jorb runs large batches of jobs on one machine. Each job moves through
states that you define, each with its own concurrency limit, rate limit and timeout.
Progress is saved to disk, so you can stop a run and resume it.

Use it for work like thousands of rate-limited API calls, crawls, or changes
across many repositories. If the work has to run on more than one machine, or
survive losing the machine, use something else.

The README at https://github.com/gaffo/jorb is the manual. For complete programs,
see examples/simplejob, examples/llm_batch and examples/aimd in the repository.
*/
package jorb
