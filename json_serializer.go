// Saving a run in files, so that a program that crashed can go on where it was.
//
// The whole run is in run.json. Rewriting that file each time a job changes would be slow, so a changed job is added
// to the end of a log instead, and run.json is rewritten in the background. Rewriting it is called a full write here.
// After a crash, the next start reads run.json and then applies the jobs in the log.
//
// Jobs go on changing during a full write, and those changes are not in the file being written. With only one log,
// deleting it after the full write would lose them. So a full write first renames the current log to the old log and
// starts a new current log. When run.json is written, only the old log is deleted.
//
// The files, if the program saves its run in run.json:
//
//   - run.json: the whole run, as of the last full write
//   - run.json.tmp: the next run.json while it is being written. One left by a crash is never read, and the next
//     full write replaces it.
//   - run.incremental.jsonl: the current log, one line per changed job
//   - run.incremental.sealed.000001.jsonl: the old log. It is only there during a full write, or after a crash in
//     one.
//
// What can be lost: once JobUpdate returns, the operating system has the change, so it survives this program crashing
// or being killed. Two cases are not covered. Until the first full write has finished there is no run.json, so the
// next start begins an empty run. And the log is not synced to the drive, so a power cut can lose changes made since
// the last full write.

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

// logLine is one line of the log. JobUpdate writes it and applyLogLine reads it back. People upgrade jorb and then go
// on with an old run, so if these fields changed, their logs could no longer be read.
type logLine[JC any] struct {
	// V is the version of this line format, always logLineVersion. A line with any other version, or none, makes
	// opening the run fail.
	V int `json:"v"`
	// Op says what the line does. The only one is "job": add the job to the run, or replace the one with its ID.
	Op string `json:"op"`
	// Job is the whole job as it was after the update, not just what changed.
	Job Job[JC] `json:"job"`
}

// savedRun is what run.json holds: a [Run], but with each job already turned into JSON. It is read back into a Run, so
// the field names must be the same.
type savedRun[OC any] struct {
	Name    string                     // the run's name
	Jobs    map[string]json.RawMessage // the JSON of each whole job, by job ID
	Overall OC                         // the run's overall context, encoded when the file is written
}

// encodeJob returns the JSON of job. The log and run.json both use it.
func encodeJob[JC any](job Job[JC]) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(job); err != nil {
		return nil, fmt.Errorf("encode job %s: %w", job.Id, err)
	}
	// The encoder adds a newline, which doesn't belong in the JSON. The result stays in memory, so Clone copies it to
	// a slice without the buffer's unused space.
	return bytes.Clone(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

// errSerializerClosed is what every write returns after Close.
var errSerializerClosed = errors.New("json serializer closed")

// JsonSerializer implements [Serializer] with files: it adds each changed job to a log, and rewrites the file with the
// whole run in the background.
// Construct with [NewJsonSerializer]; the returned *Run must be the same instance passed to [Processor.Exec].
type JsonSerializer[OC, JC any] struct {
	stateFilePath  string // the file with the whole run, called run.json in these comments
	currentLogPath string // the log that changed jobs are added to
	oldLogPath     string // what a full write renames the current log to

	cfg jsonSerializerConfig // limits for reading the log, all at their defaults

	run *Run[OC, JC] // the run being saved, the same one the program uses

	// fullWriteMu is held for the whole of a full write, so only one runs at a time.
	// When both locks are needed, fullWriteMu is taken first. JobUpdate is the exception: it only tries
	// fullWriteMu and never waits for it.
	fullWriteMu sync.Mutex

	// logMu guards the fields below. If it were held while run.json is written, every job would have to wait for that,
	// so a full write only holds it while it starts.
	logMu      sync.Mutex
	currentLog io.WriteCloser // the open current log, nil until something is saved
	stopErr    error          // once set, nothing more is written and every write returns this error
}

// NewJsonSerializer opens the run saved in the file at checkpointPath, and returns it with the serializer that keeps
// saving it. If there is no such file, the run is empty and the caller should add its jobs.
//
// If the program was killed before it called Close, the run has every change that was saved before that. If run.json is
// there but it or a log can't be read, NewJsonSerializer returns an error and leaves them all as they are.
func NewJsonSerializer[OC, JC any](checkpointPath string) (*JsonSerializer[OC, JC], *Run[OC, JC], error) {
	if err := os.MkdirAll(filepath.Dir(checkpointPath), 0700); err != nil {
		return nil, nil, err
	}
	w := newSerializerFor[OC, JC](checkpointPath)
	if err := w.openRun(); err != nil {
		return nil, nil, err
	}
	return w, w.run, nil
}

// newSerializerFor only works out the names of the files. The logs are next to run.json and named after it:
// run.incremental.jsonl and run.incremental.sealed.000001.jsonl.
func newSerializerFor[OC, JC any](stateFilePath string) *JsonSerializer[OC, JC] {
	// In a path like link/../run.json, where link is a symlink, Clean can give another folder. leftoverLogs looks for logs
	// in the clean path, so they must be written there too, or their changes would be lost. run.json itself stays at the
	// path as given, because that is where v0.0.18 saved it.
	withoutExt := strings.TrimSuffix(filepath.Clean(stateFilePath), filepath.Ext(stateFilePath))
	return &JsonSerializer[OC, JC]{
		stateFilePath:  stateFilePath,
		currentLogPath: withoutExt + ".incremental.jsonl",
		oldLogPath:     withoutExt + ".incremental.sealed.000001.jsonl",
	}
}

// openRun reads the run when the program starts: first run.json, then the changed jobs in the old log, then those in the
// current log. If there were logs, it saves the run with their jobs in run.json and deletes them, so that new changes
// start in an empty log.
func (w *JsonSerializer[OC, JC]) openRun() error {
	logs, err := w.leftoverLogs()
	if err != nil {
		return err
	}
	run, found, err := w.readRun(logs)
	if err != nil {
		return err
	}
	w.run = run
	if !found {
		// The program was killed before its first full write finished. The logs only have the jobs that changed, not
		// the ones that were still waiting, so going on from them would lose jobs. Start again with an empty run.
		return deleteLogs(logs...)
	}
	if len(logs) == 0 {
		return nil
	}
	snap, err := w.snapshotRun()
	if err != nil {
		return err
	}
	return w.saveRun(snap, logs...)
}

// saveRun saves the run in run.json and deletes the logs that are not needed after that:
//
//  1. Write snap to run.json.tmp.
//  2. Rename run.json.tmp to run.json.
//  3. Delete the logs, oldest first. Every job in them must be in snap as well.
//
// The program can be killed between any of these, or during one. The next start still gets every job as it was last saved:
//
//   - Killed before 2: run.json and the logs are as they were, and run.json.tmp is never read.
//   - Killed after 2: the logs are still there and are applied again. Each line holds a whole job, so every job ends up
//     as it was last logged. Only a change the program made without JobUpdate can be undone by this, and Close had not
//     returned yet, so it was not saved.
//   - Killed during 3: the old log is deleted first. If only the current log were gone, applying the old log would
//     put jobs back to how they were earlier.
func (w *JsonSerializer[OC, JC]) saveRun(snap *savedRun[OC], logs ...string) error {
	if err := w.writeTmpFile(snap); err != nil {
		return err
	}
	if err := w.renameTmpFile(); err != nil {
		return err
	}
	return deleteLogs(logs...)
}

// deleteLogs deletes the logs in the given order. A log that isn't there is fine: a full write has no old log if no job
// had changed yet.
func deleteLogs(logs ...string) error {
	for _, path := range logs {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// leftoverLogs returns the logs that are on disk, in the order to apply them: the old log, then the current log.
//
// Versions of jorb up to v0.0.18 could leave several old logs, numbered from 000001. All of them are returned, lowest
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

// readRun reads run.json and then applies the changed jobs in logs, in order. If there is no run.json, it returns an
// empty run and found is false.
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

	maxLineBytes := w.cfg.MaxReplayLineBytes
	if maxLineBytes == 0 {
		maxLineBytes = 256 << 20 // 256MB default
	}
	for _, path := range logs {
		if err := applyLog(path, run, maxLineBytes); err != nil {
			return nil, false, fmt.Errorf("replay %s: %w", path, err)
		}
	}
	run.Init() // after the logs, because v0.0.18 logged kicked jobs without a LastUpdate
	return run, true, nil
}

// applyLog puts every job in one log into run, in the order they were saved. A line that can't be read is an error with
// its line number. Skipping the line would silently lose a change.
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

// applyLogLine puts the job in one line of a log into run. It doesn't use UpdateJob, which would replace the time of the
// job's last change with the current time.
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

// openCurrentLog opens the current log if it isn't open yet, and creates it if it isn't there. The caller must hold
// logMu.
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

// JobUpdate saves one or more changed jobs. The [Processor] calls it each time an Exec has returned, with the jobs that
// Exec kicked and then the job itself. Only after that does it start their next Exec.
//
// JobUpdate adds the jobs to the log in the order given. It never waits for run.json to be rewritten. If no full write
// is running, it starts one in the background, so the log stays short.
//
// An error means that nothing can be saved any more: every later call fails too, and the caller must stop running
// jobs. If a full write fails in the background, the next JobUpdate or Close returns its error.
func (w *JsonSerializer[OC, JC]) JobUpdate(jobs ...Job[JC]) error {
	w.logMu.Lock()
	defer w.logMu.Unlock()
	if w.stopErr != nil {
		return w.stopErr
	}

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
	// All jobs go to the log in one write. Once that is done they are safe if the program is killed.
	//
	// If it fails, on a full disk for example, the log can end in half a line. That is left for someone to look at,
	// and the next start returns an error that names the line.
	if _, err := w.currentLog.Write(lines.Bytes()); err != nil {
		return w.stop(fmt.Errorf("write to log: %w", err))
	}

	// The next full write uses this JSON. The lock is held for all jobs together. Otherwise a full write could get a
	// done job without its kicks, and after a crash nothing would create them again.
	w.run.m.Lock()
	for i, job := range jobs {
		w.run.encoded[job.Id] = encoded[i]
	}
	w.run.m.Unlock()

	// If a full write is already running, there is nothing more to do: the jobs are in the log, and the first
	// JobUpdate after that full write starts the next one.
	if !w.fullWriteMu.TryLock() {
		return nil
	}

	// logMu must still be held here. If another job were logged after the snapshot but before the new log is started,
	// it would be in the old log only, and be lost when that is deleted.
	snap, err := w.startFullWrite()
	if err != nil {
		w.fullWriteMu.Unlock()
		return err
	}

	// Writing run.json is slow, so it happens in the background. fullWriteMu stays locked until it is done.
	go func() {
		defer w.fullWriteMu.Unlock()
		_ = w.finishFullWrite(snap) // it also keeps the error for the next call to return
	}()
	return nil
}

// stop makes every later write fail with err. If saving had already stopped, it keeps the first error, because that says
// what went wrong; later ones only follow from it. It returns the error it kept. The caller must hold logMu.
func (w *JsonSerializer[OC, JC]) stop(err error) error {
	if w.stopErr == nil {
		w.stopErr = err
	}
	return w.stopErr
}

// fullWrite does a whole full write and waits for it. The caller must hold fullWriteMu.
func (w *JsonSerializer[OC, JC]) fullWrite() error {
	w.logMu.Lock()
	snap, err := w.startFullWrite()
	w.logMu.Unlock()
	if err != nil {
		return err
	}
	return w.finishFullWrite(snap)
}

// startFullWrite does the quick part of a full write: it takes a snapshot, which is the JSON of the whole run as it is
// now, and starts a new log for the jobs that change after that. The caller must hold fullWriteMu and logMu, and pass
// the snapshot to finishFullWrite.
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

// startNewLog renames the current log to the old log and opens a new current log. The caller must hold logMu.
func (w *JsonSerializer[OC, JC]) startNewLog() error {
	// This can't replace an old log that is still needed: the last full write deleted it, or failed, and then no other
	// full write starts. If no job has changed yet, there is no current log to rename.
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

// finishFullWrite does the slow part of a full write: it writes the snapshot to run.json and deletes the old log. If it
// fails, both logs stay on disk, so the next start still finds every change. The caller must hold fullWriteMu, but not
// logMu, so that jobs can be logged meanwhile.
func (w *JsonSerializer[OC, JC]) finishFullWrite(snap *savedRun[OC]) error {
	if err := w.saveRun(snap, w.oldLogPath); err != nil {
		w.logMu.Lock()
		defer w.logMu.Unlock()
		return w.stop(fmt.Errorf("write state file: %w", err))
	}
	return nil
}

// snapshotRun returns what to write to run.json.
//
// While a processor is running, Exec may be changing a job. Reading that job could crash, or save half a change, so
// this uses the JSON from before that Exec started. If no processor is running, the program may have changed jobs
// itself, so they are all turned into JSON again.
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

// writeTmpFile writes snap to run.json.tmp. If it wrote to run.json directly, a crash halfway would destroy the run.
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

// renameTmpFile puts run.json.tmp in the place of run.json. A crash leaves either the previous one or the new one.
func (w *JsonSerializer[OC, JC]) renameTmpFile() error {
	if err := os.Rename(w.stateFilePath+".tmp", w.stateFilePath); err != nil {
		return err
	}
	slog.Debug("state file written", "file", w.stateFilePath)
	return nil
}

// Deserialize reads the run from disk again, with the changed jobs in the logs, and from then on saves that run instead
// of the one it had. Pass the returned run to [Processor.Exec].
func (w *JsonSerializer[OC, JC]) Deserialize() (*Run[OC, JC], error) {
	// Without both locks, a full write could rename or delete a file while it is being read.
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

// Close writes the whole run one last time and closes the log. Call it after [Processor.Exec] has returned. If Exec is
// still running, it can't save its jobs any more after Close, and ends the program with an error. To stop on Ctrl-C, pass
// Exec a context from [ContextWithSignals], and call Close when Exec returns.
//
// If the program is killed before Close, the next start gets the last changes from the log.
//
// It is safe to call Close twice, even at the same time: the second call waits for the first and returns the same
// result. If saving had already stopped because of an error, Close writes nothing and returns that error.
func (w *JsonSerializer[OC, JC]) Close() error {
	w.fullWriteMu.Lock() // waits for a running full write
	defer w.fullWriteMu.Unlock()

	// A run.json without jobs would look like a saved run, and the program would not add its jobs at the next start.
	if w.hasSomethingToSave() {
		_ = w.fullWrite() // an error is also kept in stopErr, which is checked below
	}

	w.logMu.Lock()
	defer w.logMu.Unlock()
	if w.currentLog != nil {
		// An error here doesn't matter: everything in this log was already written, so the next start can read it.
		_ = w.currentLog.Close()
		w.currentLog = nil
	}
	if w.stopErr == nil {
		w.stopErr = errSerializerClosed // a later JobUpdate must fail, or its jobs would silently not be saved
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
