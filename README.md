# jorb: batch workflows with adaptive rate limiting and resume, on one machine

[![Go Reference](https://pkg.go.dev/badge/github.com/gaffo/jorb.svg)](https://pkg.go.dev/github.com/gaffo/jorb)

jorb is a Go library for running large batches of jobs through a series of states on a single machine. Each state gets its own concurrency limit, rate limit and timeout. Every job's progress is saved to disk, so you can Ctrl-C a run and start it again where it left off. There is no queue, broker, database, or cluster to run.

```sh
go get github.com/gaffo/jorb
```

## When to use jorb

Use it for a big batch of work that fits on one machine, for example:

- **Thousands of LLM or other API calls** that have to stay under a rate limit.
- **Crawls and API syncs** where one listing call starts a job per page or item.
- **Code changes across many repos:** check out, edit, build, commit, open a review, then watch its status, with different limits on each state.
- **Crunching through lots of S3 data and summarizing** jorb was originally built to pull tons of access logs from s3 and yank out url parameters and collate all of that into files to power load tests with real data. It's re-entrant and high throughput nature made that a breeze and very fast.

Use something else when:

- the work has to run on several machines, or survive losing the machine or its disk
- other services send in work all the time, instead of you starting a batch
- a short script with a loop would do

# Why "concentrated" computing

Jorb is a Concentrated (as opposed to Distributed) workflow system. Single computers are BIG and FAST these days. 
You can do a lot with them, but there aren't many nice workflow composition systems that don't require all sorts of distributed craziness 
like a message queue and multiple nodes and processes.

Jorb is that system for golang.

I use it when I have complex batch jobs that need:
- To not run in a massively complex distributed computing system
- Easy to debug and expand while in flight (who doesn't code in the debugger)
- Rate limiting per state (including adaptive AIMD rate limiting)
- Concurrency controls per state
- Fancy Status bars (I found that https://github.com/vbauerster/mpb makes a good status listener, not provided currently)
- Error recovery
- State checkpointing
- Very easy to stop and restart at whim

For instance I'm currently using it to power large sets of code changes, where I need to check out packages, make changes, commit, trial build on a fleet, monitor status,
fork state depending on build success or failure, cut a CR (code review), send it via email/slack/etc, check status. Many of these have rate limits with services or sane rate limits with the
OS.

# What a program looks like

```
main:
    ctx = jorb.ContextWithSignals()         // Ctrl-C stops the run cleanly

    states = [
        { new:                       Exec: runPrompt, Concurrency, RateLimit, Timeout }
        { done:                      Terminal }
        { run-prompt-timeout:        Terminal }
        { run-prompt-unknown-error:  Terminal }
    ]

    serializer, run = jorb.NewJsonSerializer(state file)
    if run.IsEmpty():                       // nothing saved, so this is a new run
        run.AddJob(...) for each piece of work

    processor = jorb.NewProcessor(clients, states, serializer, status listener)
    processor.Exec(ctx, run)                // runs until every job is in a terminal state
    serializer.Close()                      // saves the whole run one last time

    write the results from run.Jobs

runPrompt(ctx, clients, settings, job):
    call the API
    rate limited?     return job, new, RateLimitError     // slow down and try again
    other error?      return job, run-prompt-unknown-error, the error
    otherwise         put the answer in the job, return job, done
```

Real programs built this way:

- [`examples/llm_batch`](examples/llm_batch/main.go) sends 1000 prompts to a fake LLM. Try `go run ./examples/llm_batch` in a clone of this repo, stop it with Ctrl-C, and run it again.
- [`examples/aimd`](examples/aimd/main.go) shows adaptive rate limiting on its own.
- [`example_test.go`](example_test.go) has small examples of a basic workflow, kicks and rate limiting.
- The tests in [`processor_test.go`](processor_test.go) cover most edge cases.

# Concepts

## Run
A Run is one batch: a group of jobs, a name, and settings that all the jobs share. Generally you create a run and add jobs to it, then fire it at a processor. Or you load a previous run with a serializer and fire that at a processor. It's meant to be super restartable.

You can also load up a run and spit out reports once it's been fully processed (or really at any time). It contains ALL of the state for the jobs, just not your API clients and such, which go in the [AC](#ac-application-context).

## Job
A Job is one piece of work in the run. It has:

* **An ID**, which jorb makes up.
* **A state**, which says what to do with it next, or that it is finished.
* **A history** of what went wrong: every error, listed under the state it happened in (`StateErrors`), and when the job was last updated.
* **Your data**, which is the JC described [below](#jc-job-context).

Before you execute the run, add jobs with `run.AddJob`. It puts them in `jorb.TRIGGER_STATE_NEW`, which is the starting state. There's no reason to use a different name for it, this isn't a place to get creative.

## State
A State describes one state that jobs can be in, and how to run the jobs in it. It has:

* **TriggerState:** the name of the state. Names are only used for saving and for status reports, so any name will do, but make them constants. A name that isn't in your list of states crashes jorb with a nil pointer panic that doesn't name it.
* **Exec:** the function that does the work (more in a sec).
* **Terminal:** jobs in a terminal state are not run any more. The run is complete when all jobs are in terminal states.
* **Concurrency:** how many jobs in this state can run at the same time. This is nice if they take a while, esp on network calls.
* **RateLimit:** an optional limit on how often Exec is called, shared by all jobs in the state. See [Rate limits](#rate-limits).
* **Timeout:** an optional limit on how long one Exec may take. See [Timeouts](#timeouts).

Typically you want to be pretty granular with your states. For instance in a recent workflow I have separate states for:
* File modification
* Git Add
* Git Commit
* Git Push
* Git Fetch
* Git rev-parse

This really helps with debugging and "redriving", which is sending all the jobs in one state back to another to run them again.

Each state should do something meaningful, and running it twice for the same job should give the same result. It can keep data in the job itself or in files on disk.

### Exec
This is the meat of the work:

```go
func(ctx context.Context, ac AC, oc OC, jc JC) (JC, string, []jorb.KickRequest[JC], error)
```

`ctx` is canceled when the run is stopped or the [timeout](#timeouts) is up. AC, OC and JC are [your own types](#your-program-defines-three-types). It returns:

* **JC:** the job's data, with the changes this Exec made.
* **The next state.** It's totally fine to go to the same state or to an earlier one.
* **Kicks:** optional new jobs to start. See [Kicks](#kicks).
* **An error,** which is recorded on the job. The error doesn't decide where the job goes, the state you return does, unless it [timed out](#timeouts) or the run was [stopped](#stopping). See [Errors](#errors).

# Your program defines three types

## AC: Application Context
This is where you glue your app into jorb. Generally I put implementations or funcs that let me call APIs in it, like AWS SDK clients. It lasts as long as the process and is never saved, so don't keep state here.

It must be concurrency safe, because all running jobs share it. It is a struct, so you can add functions to it and use things like mutexes. If it has a mutex, make your AC a pointer, like `*App`. Otherwise every Exec gets its own copy and locks its own mutex.

## OC: Overall Context
These are the settings that all jobs in a run need, like a database name, a file name or a work directory. They are saved with the run, and a resumed run gets the saved ones.

Prefer to keep data in each job, because that keeps concurrency simple. OC is a struct, so you can get creative, but jorb buffers its writes and doesn't take OC into account. Changing something in it while the run executes can cause concurrency problems when it is saved.

## JC: Job Context
This is the data of one job. Go wide table format here, using a union of all of the fields that all of this workflow's states will need.

You change your copy in Exec and return it. It is saved as JSON after each Exec, so use exported fields with plain data.

# Running and re-running

## Starting and resuming
`NewJsonSerializer` gives you the run saved in the state file, or an empty run if there isn't one. If `run.IsEmpty()`, add your jobs. Otherwise the jobs are already there, and every job that isn't in a terminal state continues from the state it was in.

To start over, delete the state file and the logs next to it, like `rm -rf llm_batch.state.*`.

## Errors
Most errors aren't really retryable. Give each kind its own terminal state, named `<state>-<error>` like `run-prompt-timeout` and `run-prompt-unknown-error` in `llm_batch`, and sort them out later in a text editor. That also goes for errors you don't know.

jorb is made for developing the program while it is crunching through the work. It's very common to have a bunch of unknown errors at first. Each one stops just its own job, the rest keeps moving, and once you've fixed the program you move those jobs back.

[Rate limits](#rate-limits) are the main exception. Retry counters are kind of an anti-pattern. They can be handy while you're developing, but each state's rate limit and concurrency do a better job of not overloading things.

## Moving jobs to another state
The state file is just a JSON file, so it's trivial to move jobs in bulk from a failed or terminal state back to where they should run again. In `llm_batch`, change `"State":"run-prompt-unknown-error"` to `"State":"new"` using sed, AI, or whatever you like, and start the program again. Watch out for typos: a wrong state name crashes every start until you correct it in the file.

If you need to reset a field in your own data, do it the same way: "set `Answer` to empty for every job in state `done`" is a quick job for a script or an LLM.

Stop the program before you edit the file. After a crash, a `kill -9` or a second Ctrl-C, some updates can still be in a log next to it, and the next start would apply those on top of your edit. Both examples have a `--recover` flag for this: it loads the run, calls `Close()` to write it all to the state file, and exits.

## Holding jobs in a state
You can set `Terminal: true` on a state that is fully filled out, with its Exec and everything. Its jobs then wait there instead of running. Set it back to `false` on a later run and they continue.

This is good while developing and debugging, or to stop certain actions. I turn it on in off hours so I don't send actual CRs, just all the pre-validation. A `flag.Bool` works great for this.

## Stopping
`jorb.ContextWithSignals` gives you a context that is canceled by the first Ctrl-C or SIGTERM. The processor's `Exec` then starts no more jobs, waits for the ones that are running, and returns the context's error. Call `Close()` after that, never while it is still running. A second Ctrl-C quits at once. The jobs that were running at the first one can then run again, even if they have finished since, because they are only saved once all of them have ended.

What your state's Exec returns after a stop decides what happens to its job:

* **No error:** the work is done, so the job is saved in the state you returned.
* **An error:** what you returned is dropped, even the error. (A change you made inside a map, slice or pointer stays.) The job keeps its state and runs again when you resume.

Pass `ctx` to your calls so they end quickly. An Exec that stops early must return an error, or jorb thinks the work is done.

# Limits

## Rate limits
Set a state's `RateLimit` to one of these:

* **A fixed limit,** when you know the rate, like 10 per second. Use `rate.NewLimiter(10, 1)` from `golang.org/x/time/rate`.
* **An adaptive limit (AIMD),** when you don't know the rate, when it changes, or when you can burst. It works to find a good throughput for you, within the bounds you give it. This also helps when the limit depends on where you run, like 10 per second in dev and 10k in prod.

```go
RateLimit: jorb.NewAIMDRateLimiter(100, 10, 200), // start, min, max per second
```

When the API turns you away, return a `RateLimitError` and the same state to try again:

```go
return jc, jorb.TRIGGER_STATE_NEW, nil, &jorb.RateLimitError{Err: err}
```

AIMD stands for Additive Increase, Multiplicative Decrease. Each `RateLimitError` halves the rate, at most once per 500ms, and successful calls raise it by 1 per second, normally at most once a second. The rate stays within the bounds, but a burst at the start or after a quiet moment can briefly go over it. You can tune this with [`NewAIMDRateLimiterWithConfig`](ratelimit.go). With a fixed limit, a `RateLimitError` is only recorded on the job.

## Timeouts
It's a good idea to give each state its own timeout, because a git add should take a lot less time than a build.

```go
Timeout: &jorb.Timeout{Duration: time.Minute, FailState: "run-prompt-timeout"},
```

When the time is up, `ctx` is canceled. If you return its error, the job goes to `FailState`, whatever state you return, and `StateErrors` records `timed out after 1m0s`. An Exec that ignores `ctx` is not interrupted.

Waiting for the rate limit doesn't count, and each try gets the full time. On a terminal state a timeout does nothing.

# Kicks
Kicks are how you fork a workflow. For instance if you get data from a table and want to fire a lot of S3 fetches, return a `KickRequest` for each, with its JC and starting state. It's fine to send the job that kicked everything else to a terminal state and let the new jobs do the rest, or to re-use it as the first of many.

A kick creates new jobs with ids like these, where `9a22538a` is the job that kicked them:

```
9a22538a->0
9a22538a->1
9a22538a->2
```

# Results
Put results in the JC, and write your output from `run.Jobs` after `Exec` returns, as [`llm_batch`](examples/llm_batch/main.go) does.

# States that change something outside
If a state sends or creates something, like an email or a CR, do only that one thing in it and return right away, so that it is recorded in the log quickly. If it worked, return no error, even if the run was just [stopped](#stopping), or it is sent again when you resume. The same happens if the program crashes or is killed right in between. That's unlikely, except if you press Ctrl-C twice.

# StatusListener
A status listener gets the number of jobs waiting, executing and completed in each state. `Completed` is only counted for terminal states. It is called at the start and when jobs move to another state or kick new ones, not when they retry the same state or after a stop. One call can cover several moves. I hook this up to a hash of progress bars per state. Implement `StatusUpdate` to make your own, or use `NilStatusListener`.

# Logging
jorb logs with slog, and it's VERY spammy at Info level. `slog.SetLogLoggerLevel(slog.LevelWarn)` hides that, unless you replaced slog's default logger.

# Persistence (JsonSerializer)
Each time an Exec finishes, the job is added to a log next to the state file (after a [stop](#stopping), once all running jobs have ended). The whole state file is rewritten in the background while jobs run, one write after another, so your jobs don't wait for it. `Close()` writes it one last time.

If saving fails, say because the disk is full, the program stops, because carrying on would lose work. The logs stay on disk, and the next start picks them up if there is a state file.

What you can lose:

* **App crash or `kill -9`:** nothing that was saved, once the state file exists. It is first written when the first Exec finishes. If you crash before that, the next start is an empty run and you add your jobs again.
* **Power cut or OS crash:** possibly the updates since the state file was last rewritten.

If a crash or a full disk cuts off the last line of a log, `NewJsonSerializer` returns an error with the file and line number. That update was never fully saved, so delete the line and start again. Kicks are saved just above the job that kicked them. So if the line is a job like `9a22538a`, or one of its kicks like `9a22538a->1`, also delete the `9a22538a->` lines right above it, or those jobs are kicked twice.

If you don't need to resume, make the run with `jorb.NewRun` and use `NilSerializer`, which saves nothing.

# Processor
This does all the work: construct it with an app context and states, then `Exec` a run. It blocks until processing finishes, invoking exec functions, JSON persistence, and the status listener as needed.

# The Zen of Jorb
Jorb lets you incrementally write large batch jobs while also making progress on those jobs. 
Lets take an example of pulling and aggregating TB of ALB log files from S3 and aggregating it into a few gigs, where there are around 100k 100MB gzipped files, and yes this could be done with athena now. 
This problem is quite large and has several bottlenecks:
* Your network pipe, eg you can't pull TB of data at once
* S3 rate limits, eg you can't issue 100k concurrent reads
* Your local disk size, ram, and cpu speed

The first step would be to just list all of the files... This might actually take quite a while.

So write a new jorb application that starts on this problem. You know that you have at least these phases:
* List files 
* ProcessPage
* Fetch file
* Read file and extract wanted data to an output
* Delete file
* Aggregate all of the data into one file
  
Yes this sounds like a map reduce but bear with me.

So lets write a main, the first thing the main should do is make a state that is simple like this:
STATE_NEW: 
  processor: listFiles
  concurrency: 1
  terminal: false
ProcessPage:
  terminal: true
FetchFile:
  terminal: true
ExtractFile:
  terminal: true
DeleteFile:
    terminal: true

OC:
  s3Bucket: string
  path: string
  tmpDir: string
JC:
  pageJson: interface{}
  filePath: string
  localPath: string

Cool, now just implement listFiles, which should walk down the list of the OC's bucket and path in pages and kick a ProcessPage for each page with pageJson being the list results for the pages
And run the app... the app will do all of the s3 listing for you which is non trivial and it will save all that goodness to the state file.

REAL PROGRESS IS BEING MADE!

Now while that's running you can start implemeting on ProcessPage... 

ProcessPage:
  terminal: false
  processor: processPage
  concurrency: 1
ProcessPageComplete:
  terminal: true

If you were a human you'd just implement a stub of processPage, start the app in a debugger (once all the pages are listed) and then see what we got back in list pages. Having concurrecny 1 lets you have just one of these in the debugger at once.

If you were an ai youd likely know the structure of the pages and you could more fully implement ProcessPage...

processPage() {
  kicks = []
  for file in page {
    kicks.append(jc(state: TetchFile, filePath:file.path,localPath: oc.tmpDir + file.path)
  }
  return ProcessPageComplete, kicks
}

cool, run this in the debugger and see that it's working and you get one of these pages done... or if you're an ai run it and kill it (killing is safe) and check the run.json and see if it's processing well

now lets kick ProcesPage up to concurrency like 100 and let it rip...

now you can start on fetch file, that's more complicated.

ProcessPage:
  concurrency: 100

FetchFile:
  concurrency: 1
  processor: fetchFile
  terminal: false
  rateLimit: AIMD(1, 500, 1) // you theorize that you can get up to 500 concurrent fetches from s3

Do the same, trivially implemnt fetcchFile... run it in the debugger concurrency 1... start implementing your way through all of the code
If you have errors you don't know how to deal with, make a new state for them:
FetchFile_UnknownError:
  terminal: true

And just route anything to that... 

For stuff you do know how to do, just writ ehte file out to the output path and go on

// CR: please stuff an example like processPage in here with pseudo code for fetching from S3 and writing to a file

While you are debugging, the pages are still being converted to jobs... 

REAL PROGRESS IS BEING MADE

Now you've got it implemented, 

FetchFile:
  concurrency: 30 // what you think your machine can handle, AIMD will take care of the rest

Now you start on Extract... same deal concurrency 1... and start the app in the debugger... while you're figuring out how to extract, the system is pulling tons of data from S3
And everythign is re-entrant an safe.

REALLY REAL PROGRESS IS BEING MADE

the rest is an exercise for the reader.

# Other Notes
This is beta software. I am point releasing it every breaking change at the v0.0.x level. 

There are places where jorb just crashes if the app is in an invalid state. The nice thing
is every job completion goes to the log, so you usually lose little information.

Throughput: speaking of throughput, there's definitely room for improvement here.  Too much work is getting queued up for the processors. 
Too much work is stacking up on the return queue.

Metrics: I'd really like to get metrics around how long states are taking, how many are executing on average, and where the bottle necks are. I think that many of the
states can be dynamically adjusted on concurrency for optimal performance (when you do memory or disk or cpu heavy jobs).

Testing and refactoring is needed. It's getting better but testing a system like this is complex, and I need to pull some of the major functions into their own functions so I can test a lot of the edge cases
without firing up a big job.
