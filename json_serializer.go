// Saving and loading a run as JSON.
//
// The run lives in a state file (run.json). Rewriting that file on every job update would be slow, so each
// update is added to the end of a log instead, and the whole state file is rewritten in the background. A
// start after a crash reads the state file and then applies the updates in the log.
//
// A full write of the state file takes a while, and updates that arrive meanwhile have to go somewhere. They are
// not in the file being written, so they need a log that stays when the write is done. That is why a full write
// renames the current log to the old log and starts a new current log. The old log only exists while a full
// write is running, or after a crash during one.
//
// Files, for a state file called run.json:
//
//   - run.json: the whole run, as of the last full write
//   - run.json.tmp: a full write that has not finished. One left by a crash is never read, and the next full
//     write replaces it.
//   - run.incremental.jsonl: the current log, one line per job update
//   - run.incremental.sealed.000001.jsonl: the old log, with the updates from before the running full write. It
//     is deleted once that write has finished.
//
// What can be lost: once JobUpdate returns, the operating system has the update, so it survives this program
// crashing or being killed. Two cases are not covered. Until the first full write has finished there is no
// state file, so a restart begins an empty run. And the log is not synced to the drive, so a power cut can
// lose updates made since the last full write.

package jorb

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// logLineVersion is the version of the log line format this code writes and reads. It is not the version of jorb.
const logLineVersion = 1

type jsonSerializerConfig struct {
	// MaxReplayLineBytes is the longest log line that can be read. 0 means 256MB.
	MaxReplayLineBytes int
}

// logLine is one line of the log. JobUpdate writes it and applyLogLine reads it back. Runs are resumed across
// versions of jorb, so changing its fields breaks files people already have.
type logLine[JC any] struct {
	// V is the version of this line format, always logLineVersion. A line with any other version, or none, makes
	// opening the run fail.
	V int `json:"v"`
	// Op says what the line does. The only one is "job": add the job to the run, or replace the one with its ID.
	Op string `json:"op"`
	// Job is the whole job as it was after the update, not just what changed.
	Job Job[JC] `json:"job"`
}

// savedRun is what the state file holds: a [Run] with its jobs already encoded. The file is read back into a Run,
// so the field names must be the same.
type savedRun[OC any] struct {
	Name    string                     // the run's name
	Jobs    map[string]json.RawMessage // the JSON of each whole job, by job ID
	Overall OC                         // the run's overall context, encoded when the file is written
}

// encodeJob returns the JSON of job. The log and the state file both use it.
func encodeJob[JC any](job Job[JC]) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(job); err != nil {
		return nil, fmt.Errorf("encode job %s: %w", job.Id, err)
	}
	// The encoder ends with a newline. Clone drops the buffer's spare room, because these are kept.
	return bytes.Clone(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

// errSerializerClosed is what every write returns after Close.
var errSerializerClosed = errors.New("json serializer closed")

// JsonSerializer implements [Serializer] with files on disk: it logs each job update, and rewrites the file that
// holds the whole run in the background.
// Construct with [NewJsonSerializer]; the returned *Run must be the same instance passed to [Processor.Exec].
type JsonSerializer[OC, JC any] struct {
	stateFilePath  string // the state file, such as run.json
	currentLogPath string // the log that updates are added to
	oldLogPath     string // where startFullWrite moves the current log

	cfg jsonSerializerConfig // limits for reading the log, all at their defaults

	run *Run[OC, JC] // the run being saved, the same one the program uses

	// fullWriteMu is held for the whole of a full write, so only one runs at a time.
	// When both locks are needed, fullWriteMu is taken first. JobUpdate is the exception: it only tries
	// fullWriteMu and never waits for it.
	fullWriteMu sync.Mutex

	// logMu guards the fields below. It is never held while the state file is being written, so a full write
	// does not hold up job updates.
	logMu      sync.Mutex
	currentLog io.WriteCloser // the open current log, nil until the first job update
	stopErr    error          // once set, nothing more is written and every write returns this error
}

// NewJsonSerializer opens the run saved in the state file at checkpointPath, and returns it with the serializer
// that keeps saving it. If there is no state file, the run is empty and the caller should add its jobs.
//
// If the last process stopped without calling Close, the run continues from the last job update it saved. If
// any of its files can't be read, NewJsonSerializer returns an error and leaves them all as they are.
func NewJsonSerializer[OC, JC any](checkpointPath string) (*JsonSerializer[OC, JC], *Run[OC, JC], error) {
	if err := os.MkdirAll(filepath.Dir(checkpointPath), 0700); err != nil {
		return nil, nil, err
	}
	w := newSerializerFor[OC, JC](checkpointPath)
	steps, err := w.loadRun()
	if err != nil {
		return nil, nil, err
	}
	if err := runSteps(steps); err != nil {
		return nil, nil, err
	}
	return w, w.run, nil
}

// newSerializerFor works out where the files go and does nothing on disk. The logs are next to the state file and
// named after it: for .../run.json they are .../run.incremental.jsonl and .../run.incremental.sealed.000001.jsonl.
func newSerializerFor[OC, JC any](stateFilePath string) *JsonSerializer[OC, JC] {
	withoutExt := strings.TrimSuffix(stateFilePath, filepath.Ext(stateFilePath))
	return &JsonSerializer[OC, JC]{
		stateFilePath:  stateFilePath,
		currentLogPath: withoutExt + ".incremental.jsonl",
		oldLogPath:     withoutExt + ".incremental.sealed.000001.jsonl",
	}
}

// loadRun reads the run at startup: the state file, then the updates in the old log and in the current log. It
// changes nothing on disk. It returns the steps that do, which leave only the state file, with everything in it.
func (w *JsonSerializer[OC, JC]) loadRun() (steps []func() error, err error) {
	logs, err := w.leftoverLogs()
	if err != nil {
		return nil, err
	}
	run, found, err := w.readRun(logs)
	if err != nil {
		return nil, err
	}
	w.run = run
	if !found {
		// The logs have the jobs that were updated, but not the ones still waiting, so they don't make a run.
		return deleteSteps(logs...), nil
	}
	if len(logs) == 0 {
		return nil, nil
	}
	snap, err := w.snapshotRun()
	if err != nil {
		return nil, err
	}
	return w.saveSteps(snap, logs...), nil
}

// saveSteps returns the steps that write snap to the state file and then delete the logs, oldest first. Every update
// in those logs must be in snap. A full write uses them, and so does a start that finds logs.
//
// The program may be killed at any point, any number of times. The next start always gets the same run:
//
//   - Before the rename, the state file and the logs are as they were, and a .tmp file is never read.
//   - After the rename, the state file has every update in the logs. Applying them again changes nothing: each
//     line holds a whole job, and the last line for a job is what the state file already has.
//   - The old log is deleted first. If only the current log were deleted, applying the old one would put jobs back
//     to an earlier step.
func (w *JsonSerializer[OC, JC]) saveSteps(snap *savedRun[OC], logs ...string) []func() error {
	steps := []func() error{
		func() error { return w.writeTmpFile(snap) },
		w.renameTmpFile,
	}
	return append(steps, deleteSteps(logs...)...)
}

// deleteSteps returns one step for each log, which deletes it if it is there. A full write has no old log if no job
// was updated before it.
func deleteSteps(logs ...string) []func() error {
	var steps []func() error
	for _, path := range logs {
		steps = append(steps, func() error {
			if err := os.Remove(path); !os.IsNotExist(err) {
				return err
			}
			return nil
		})
	}
	return steps
}

// runSteps runs the steps in order and stops at the first error.
func runSteps(steps []func() error) error {
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// leftoverLogs returns the logs that are on disk, in the order to apply them: the old log, then the current log.
//
// Versions of jorb up to v0.0.18 could leave several old logs, numbered from 000001. They are all returned, lowest
// number first.
func (w *JsonSerializer[OC, JC]) leftoverLogs() ([]string, error) {
	dir := filepath.Dir(w.stateFilePath)
	entries, err := os.ReadDir(dir) // sorted by name, so the numbers are in order
	if err != nil {
		return nil, err
	}
	oldLogPrefix := strings.TrimSuffix(filepath.Base(w.oldLogPath), "000001.jsonl")
	var logs []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), oldLogPrefix) && strings.HasSuffix(e.Name(), ".jsonl") {
			logs = append(logs, filepath.Join(dir, e.Name()))
		}
	}
	if _, err := os.Stat(w.currentLogPath); err == nil {
		logs = append(logs, w.currentLogPath)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return logs, nil
}

// readRun reads the state file and applies the updates in logs to it, in order. If there is no state file it
// returns an empty run and found is false. It changes nothing on disk.
func (w *JsonSerializer[OC, JC]) readRun(logs []string) (run *Run[OC, JC], found bool, err error) {
	data, err := os.ReadFile(w.stateFilePath)
	if os.IsNotExist(err) {
		var oc OC
		run = NewRun[OC, JC]("default", oc)
		run.encoded = map[string]json.RawMessage{}
		return run, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	run = &Run[OC, JC]{encoded: map[string]json.RawMessage{}}
	if err := json.Unmarshal(data, run); err != nil {
		return nil, false, fmt.Errorf("read %s: %w", w.stateFilePath, err)
	}
	run.Init()

	maxLineBytes := w.cfg.MaxReplayLineBytes
	if maxLineBytes == 0 {
		maxLineBytes = 256 << 20 // 256MB default
	}
	for _, path := range logs {
		if err := applyLog(path, run, maxLineBytes); err != nil {
			return nil, false, fmt.Errorf("replay %s: %w", path, err)
		}
	}
	return run, true, nil
}

// applyLog applies every job update in one log to run, in the order they were written. Any line that
// can't be read is an error that gives its line number, because skipping it would silently lose an update.
func applyLog[OC, JC any](path string, run *Run[OC, JC], maxLineBytes int) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	buf := make([]byte, 0, 64<<10)
	sc.Buffer(buf, maxLineBytes)
	lineNum := 0
	for sc.Scan() {
		lineNum++
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if err := applyLogLine[OC, JC](line, run); err != nil {
			return fmt.Errorf("line %d: %w", lineNum, err)
		}
	}
	return sc.Err()
}

// applyLogLine applies the job update in one line of a log to run. The job keeps the LastUpdate it was saved with.
func applyLogLine[OC, JC any](line []byte, run *Run[OC, JC]) error {
	var rec logLine[JC]
	if err := json.Unmarshal(line, &rec); err != nil {
		return err
	}
	if rec.V != logLineVersion {
		return fmt.Errorf("unsupported log line version %d", rec.V)
	}
	switch rec.Op {
	case "job":
		run.Jobs[rec.Job.Id] = rec.Job
	default:
		return fmt.Errorf("unknown op %q", rec.Op)
	}
	return nil
}

// openCurrentLog opens the current log if it is not open yet, creating it if needed, and keeps it open for later
// updates.
// The caller must hold logMu.
func (w *JsonSerializer[OC, JC]) openCurrentLog() error {
	if w.currentLog != nil {
		return nil
	}
	f, err := os.OpenFile(w.currentLogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	w.currentLog = f
	return nil
}

// JobUpdate saves one or more changed jobs. The [Processor] calls it each time a job finishes a step, before
// the job's next step starts, passing the jobs it kicked followed by the job itself.
//
// It adds the jobs to the log, in the order given, and returns without waiting for the state file. If no full
// write is running, it also starts one in the background, so while jobs keep finishing the state file is
// rewritten over and over and the log stays short.
//
// An error means saving has stopped for good: this and every later call fails, and the caller must stop
// running jobs, because their progress can't be saved. A background full write has no caller to report to, so
// its error comes back from the next call here, or from Close.
func (w *JsonSerializer[OC, JC]) JobUpdate(jobs ...Job[JC]) error {
	w.logMu.Lock()
	defer w.logMu.Unlock()
	if w.stopErr != nil {
		return w.stopErr
	}

	// Add the jobs to the log in one write. From here on they survive this program being killed.
	if err := w.openCurrentLog(); err != nil {
		return w.stop(fmt.Errorf("open log: %w", err))
	}
	var lines bytes.Buffer
	encoded := make([]json.RawMessage, len(jobs))
	for i, job := range jobs {
		data, err := encodeJob(job)
		if err != nil {
			return w.stop(err)
		}
		fmt.Fprintf(&lines, `{"v":%d,"op":"job","job":%s}`+"\n", logLineVersion, data) // a logLine
		encoded[i] = data
	}
	// A failed write can leave half a line at the end of the log. It stays there for someone to look at, and the
	// next start fails on it.
	if _, err := w.currentLog.Write(lines.Bytes()); err != nil {
		return w.stop(fmt.Errorf("write to log: %w", err))
	}

	// Keep the JSON for the next full write. All jobs go in under one lock, so a full write never has a finished
	// job without the jobs it kicked.
	w.run.m.Lock()
	for i, job := range jobs {
		w.run.encoded[job.Id] = encoded[i]
	}
	w.run.m.Unlock()

	// fullWriteMu is taken while a full write is running. Leave that write to finish: the jobs are in the log, and
	// the first update after it finishes starts the next one.
	if !w.fullWriteMu.TryLock() {
		return nil
	}

	// Take a snapshot and start a new log while we still hold logMu, so no update can fall between the two.
	snap, err := w.startFullWrite()
	if err != nil {
		w.fullWriteMu.Unlock()
		return err
	}

	// Writing the snapshot to disk is the slow part, so it happens in the background. fullWriteMu stays locked
	// until it is done.
	go func() {
		defer w.fullWriteMu.Unlock()
		_ = w.finishFullWrite(snap) // it also records the error, for the next call to return
	}()
	return nil
}

// stop records why saving stopped and returns it. If saving had already stopped, it keeps and returns the first
// error, so every later write reports what went wrong first. The caller must hold logMu.
func (w *JsonSerializer[OC, JC]) stop(err error) error {
	if w.stopErr == nil {
		w.stopErr = err
	}
	return w.stopErr
}

// fullWrite does one full write from start to finish. The caller must hold fullWriteMu.
func (w *JsonSerializer[OC, JC]) fullWrite() error {
	w.logMu.Lock()
	snap, err := w.startFullWrite()
	w.logMu.Unlock()
	if err != nil {
		return err
	}
	return w.finishFullWrite(snap)
}

// startFullWrite is the quick first half of a full write: it takes a snapshot of the run and starts a new log. Every
// update in the old log is also in the snapshot, so the old log can go once the snapshot is on disk.
// The caller must hold fullWriteMu and logMu, and pass the snapshot to finishFullWrite.
func (w *JsonSerializer[OC, JC]) startFullWrite() (*savedRun[OC], error) {
	if w.stopErr != nil {
		return nil, w.stopErr
	}
	snap, err := w.snapshotRun()
	if err != nil {
		return nil, w.stop(err)
	}
	if err := w.startNewLog(); err != nil {
		return nil, w.stop(fmt.Errorf("start new log: %w", err))
	}
	return snap, nil
}

// startNewLog makes the current log the old log and opens a new current log. The caller must hold logMu.
func (w *JsonSerializer[OC, JC]) startNewLog() error {
	// The name of the old log is free: the last full write deleted its old log, or it failed and we never get here.
	// There is no current log if no job has been updated yet.
	if w.currentLog != nil {
		if err := w.currentLog.Close(); err != nil {
			return err
		}
		w.currentLog = nil
		if err := os.Rename(w.currentLogPath, w.oldLogPath); err != nil {
			return err
		}
	}
	return w.openCurrentLog()
}

// finishFullWrite is the slow second half of a full write: it writes the snapshot to the state file, then deletes
// the old log. If the write fails, both logs stay on disk for the next start to apply.
// The caller must hold fullWriteMu but not logMu, so that updates can be logged in the meantime.
func (w *JsonSerializer[OC, JC]) finishFullWrite(snap *savedRun[OC]) error {
	if err := runSteps(w.saveSteps(snap, w.oldLogPath)); err != nil {
		w.logMu.Lock()
		defer w.logMu.Unlock()
		return w.stop(fmt.Errorf("write state file: %w", err))
	}
	return nil
}

// snapshotRun returns what to write to the state file. It holds the JSON of the jobs, not the jobs, so it can be
// written while they run. If no processor is running, it encodes the jobs again first, to save everything as it
// is now.
func (w *JsonSerializer[OC, JC]) snapshotRun() (*savedRun[OC], error) {
	w.run.m.Lock()
	defer w.run.m.Unlock()
	if !w.run.running {
		if err := w.run.encodeJobs(); err != nil {
			return nil, err
		}
	}
	return &savedRun[OC]{Name: w.run.Name, Jobs: maps.Clone(w.run.encoded), Overall: w.run.Overall}, nil
}

// writeTmpFile writes snap to the .tmp file, so that a crash can't leave half a state file.
func (w *JsonSerializer[OC, JC]) writeTmpFile(snap *savedRun[OC]) error {
	tmpPath := w.stateFilePath + ".tmp"
	dir := filepath.Dir(w.stateFilePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(snap); err != nil {
		f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// renameTmpFile makes the .tmp file the new state file, in one go.
func (w *JsonSerializer[OC, JC]) renameTmpFile() error {
	if err := os.Rename(w.stateFilePath+".tmp", w.stateFilePath); err != nil {
		return err
	}
	slog.Debug("state file written", "file", w.stateFilePath)
	return nil
}

// Deserialize reads the run back from disk, including the updates still in a log, and saves that run from now on
// instead of the one it had. Pass the returned run to [Processor.Exec].
func (w *JsonSerializer[OC, JC]) Deserialize() (*Run[OC, JC], error) {
	// Hold both locks so that no file is renamed or deleted while we read.
	w.fullWriteMu.Lock()
	defer w.fullWriteMu.Unlock()
	w.logMu.Lock()
	defer w.logMu.Unlock()
	logs, err := w.leftoverLogs()
	if err != nil {
		return nil, err
	}
	run, _, err := w.readRun(logs)
	if err != nil {
		return nil, err
	}
	w.run = run
	return run, nil
}

var _ Serializer[any, any] = (*JsonSerializer[any, any])(nil)

// Close writes the whole run to the state file one last time and closes the log. Call it when the processor is
// done, or on SIGINT/SIGTERM. If the program is killed before it gets here, the next start applies the updates
// in the log instead. It is safe to call twice, even at the same time: the second call waits for the first and
// returns the same result.
//
// If saving had already stopped because of an error, Close writes nothing and returns that error.
func (w *JsonSerializer[OC, JC]) Close() error {
	w.fullWriteMu.Lock() // waits for a running full write
	defer w.fullWriteMu.Unlock()

	// A state file with no jobs would look like a saved run at the next start, so don't create one.
	if w.hasSomethingToSave() {
		_ = w.fullWrite() // an error is also kept in stopErr, which is checked below
	}

	w.logMu.Lock()
	defer w.logMu.Unlock()
	if w.currentLog != nil {
		// Closing can't lose anything: updates that came in during the last full write are in the current log,
		// and the next start applies them.
		_ = w.currentLog.Close()
		w.currentLog = nil
	}
	if w.stopErr == nil {
		w.stopErr = errSerializerClosed // later updates fail instead of going nowhere
	}
	if w.stopErr != errSerializerClosed {
		return fmt.Errorf("final checkpoint on close: %w", w.stopErr)
	}
	return nil
}

// hasSomethingToSave reports whether the run has jobs or was saved before.
func (w *JsonSerializer[OC, JC]) hasSomethingToSave() bool {
	w.run.m.Lock()
	defer w.run.m.Unlock()
	if len(w.run.Jobs) > 0 {
		return true
	}
	_, err := os.Stat(w.stateFilePath)
	return err == nil
}
