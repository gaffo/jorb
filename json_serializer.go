// Saving and loading a run as JSON.
//
// The run lives in a state file (run.json). Rewriting that file on every job update would be slow, so each
// update is added to the end of a log instead, and the whole state file is rewritten in the background. A
// restart reads the state file and then applies whatever is in the logs.
//
// Files, for a state file called run.json:
//
//   - run.json: the whole run, as of the last full write
//   - run.json.tmp: a full write that has not finished. One left by a crash is never read, and the next full
//     write replaces it.
//   - run.incremental.jsonl: the current log, one line per job update
//   - run.incremental.sealed.000001.jsonl: the old log. It holds the updates made before the running full
//     write started, and is deleted once that write has finished.
//
// What can be lost: once JobUpdate returns, the operating system has the update, so it survives this program
// crashing or being killed. Two cases are not covered. Until the first full write has finished there is no
// state file, so a restart begins an empty run. And logs are not synced to the drive, so a power cut can
// lose updates made since the last full write.

package jorb

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const jsonlRecordVersion = 1

type jsonSerializerConfig struct {
	// MaxReplayLineBytes caps individual JSONL line size during replay (default 256MB if zero).
	// Increase for large job contexts; decrease to limit memory usage on constrained systems.
	MaxReplayLineBytes int
}

// jsonlRecord is one line of the log. JobUpdate writes it and applyJSONLLine reads it back. Runs are resumed
// across versions of jorb, so changing its fields breaks files people already have.
type jsonlRecord[JC any] struct {
	V   int     `json:"v"`
	Op  string  `json:"op"`
	Job Job[JC] `json:"job"`
}

// savedRun is what the state file holds: a [Run] with everything already encoded. It must have the same fields.
type savedRun struct {
	Name    string
	Jobs    map[string]json.RawMessage
	Overall json.RawMessage
}

// encodeJSON returns the JSON of v, for the log and the state file.
func encodeJSON(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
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
	checkpointPath string
	dir            string
	stem           string
	appendPath     string // the current log
	oldAppendPath  string // the old log, see startCheckpoint

	cfg jsonSerializerConfig

	run *Run[OC, JC]

	// ckMu is held for the whole of a full write, so only one runs at a time.
	// When both locks are needed, ckMu is taken first. JobUpdate is the exception: it only tries ckMu and
	// never waits for it.
	ckMu sync.Mutex

	// appendMu guards the fields below. It is never held while the state file is being written, so a full
	// write does not hold up job updates.
	appendMu   sync.Mutex
	appendFile *os.File // the current log, nil until the first job update
	stopErr    error    // once set, nothing more is written and every write returns this error
}

// incrementalStemPaths works out where the logs go: next to the state file, named after it.
// For .../run.json the stem is "run" and the current log is .../run.incremental.jsonl.
func incrementalStemPaths(checkpointPath string) (dir, stem, appendPath string) {
	dir = filepath.Dir(checkpointPath)
	base := filepath.Base(checkpointPath)
	ext := filepath.Ext(base)
	if ext != "" {
		stem = strings.TrimSuffix(base, ext)
	} else {
		stem = base
	}
	appendPath = filepath.Join(dir, stem+".incremental.jsonl")
	return dir, stem, appendPath
}

// NewJsonSerializer reads the state file at checkpointPath and returns the run saved in it, plus the
// serializer that keeps saving that run. If there is no state file, the run is empty and the caller should
// add its jobs.
//
// If the last process stopped without calling Close, the job updates it logged after its last full write are
// applied too, so the run continues from the last update. It returns an error, and leaves the state file and
// logs as they are, if any of them can't be read.
func NewJsonSerializer[OC, JC any](checkpointPath string) (*JsonSerializer[OC, JC], *Run[OC, JC], error) {
	dir, stem, appendPath := incrementalStemPaths(checkpointPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, nil, err
	}

	w := &JsonSerializer[OC, JC]{
		checkpointPath: checkpointPath,
		dir:            dir,
		stem:           stem,
		appendPath:     appendPath,
		oldAppendPath:  filepath.Join(dir, stem+".incremental.sealed.000001.jsonl"),
	}

	logs, err := w.listLogs()
	if err != nil {
		return nil, nil, err
	}
	run, found, err := w.readStateFileAndLogs(logs)
	if err != nil {
		return nil, nil, err
	}
	w.run = run

	// Clear out the logs, so this process starts with none. Their updates are in memory now, so save those to
	// the state file first. With no state file the logs belong to a run that can't be resumed.
	if found && len(logs) > 0 {
		snap, err := w.snapshotRun()
		if err != nil {
			return nil, nil, err
		}
		if err := w.writeCheckpointAtomic(snap); err != nil {
			return nil, nil, err
		}
	}
	for _, path := range logs {
		// Oldest first: if we are killed partway, the next start applies the logs that are left, and an older
		// log without the newer one would put jobs back to an earlier step.
		if err := os.Remove(path); err != nil {
			return nil, nil, err
		}
	}

	return w, run, nil
}

// listLogs returns the logs on disk, oldest first. There can be more than one old log, because versions up to
// v0.0.18 numbered them and could leave several.
func (w *JsonSerializer[OC, JC]) listLogs() ([]string, error) {
	entries, err := os.ReadDir(w.dir) // sorted by name, which is also the order of the zero-padded numbers
	if err != nil {
		return nil, err
	}
	var logs []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), w.stem+".incremental.sealed.") && strings.HasSuffix(e.Name(), ".jsonl") {
			logs = append(logs, filepath.Join(w.dir, e.Name()))
		}
	}
	// The current log is newer than every old one.
	if _, err := os.Stat(w.appendPath); err == nil {
		logs = append(logs, w.appendPath)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return logs, nil
}

// readStateFileAndLogs reads the state file and applies the updates in logs to it, in order. If there is no
// state file it returns an empty run and found is false. It changes nothing on disk.
func (w *JsonSerializer[OC, JC]) readStateFileAndLogs(logs []string) (run *Run[OC, JC], found bool, err error) {
	data, err := os.ReadFile(w.checkpointPath)
	if os.IsNotExist(err) {
		// Logs alone don't make a run: they only have the jobs that were updated, not the ones still waiting.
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
		return nil, false, fmt.Errorf("read %s: %w", w.checkpointPath, err)
	}
	run.Init()

	maxLineBytes := w.cfg.MaxReplayLineBytes
	if maxLineBytes == 0 {
		maxLineBytes = 256 << 20 // 256MB default
	}
	for _, path := range logs {
		if err := replayJSONLFile(path, run, maxLineBytes); err != nil {
			return nil, false, fmt.Errorf("replay %s: %w", path, err)
		}
	}
	return run, true, nil
}

// replayJSONLFile applies every job update in one log to run, in the order they were written. Any line that
// can't be read is an error that gives its line number, because skipping it would silently lose an update.
func replayJSONLFile[OC, JC any](path string, run *Run[OC, JC], maxLineBytes int) error {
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
		if err := applyJSONLLine[OC, JC](line, run); err != nil {
			return fmt.Errorf("line %d: %w", lineNum, err)
		}
	}
	return sc.Err()
}

// applyJSONLLine applies the job update in one line of a log to run.
func applyJSONLLine[OC, JC any](line []byte, run *Run[OC, JC]) error {
	var rec jsonlRecord[JC]
	if err := json.Unmarshal(line, &rec); err != nil {
		return err
	}
	if rec.V != jsonlRecordVersion {
		return fmt.Errorf("unsupported JSONL record version %d", rec.V)
	}
	switch rec.Op {
	case "job":
		run.UpdateJob(rec.Job)
	default:
		return fmt.Errorf("unknown op %q", rec.Op)
	}
	return nil
}

// openAppendIfNotOpen opens the current log, creating it if needed, and keeps it open for later updates.
// The caller must hold appendMu.
func (w *JsonSerializer[OC, JC]) openAppendIfNotOpen() error {
	if w.appendFile != nil {
		return nil
	}
	f, err := os.OpenFile(w.appendPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	w.appendFile = f
	return nil
}

// JobUpdate saves one or more changed jobs. The [Processor] calls it each time a job finishes a step, before
// the job's next step starts, passing the jobs it kicked followed by the job itself.
//
// It adds the jobs to the log, in the order given, and returns without waiting for the state file. If no full
// write is running, it also starts one in the background, so while jobs keep finishing the state file is
// rewritten over and over and the logs stay short.
//
// An error means saving has stopped for good: this and every later call fails, and the caller must stop
// running jobs, because their progress can't be saved. A background full write has no caller to report to, so
// its error comes back from the next call here, or from Close.
func (w *JsonSerializer[OC, JC]) JobUpdate(jobs ...Job[JC]) error {
	w.appendMu.Lock()
	defer w.appendMu.Unlock()
	if w.stopErr != nil {
		return w.stopErr
	}

	// Add the jobs to the log in one write. From here on they survive this program being killed.
	if err := w.openAppendIfNotOpen(); err != nil {
		return w.stop(fmt.Errorf("open log: %w", err))
	}
	var lines bytes.Buffer
	encoded := make([]json.RawMessage, len(jobs))
	for i, job := range jobs {
		data, err := encodeJSON(job)
		if err != nil {
			return w.stop(fmt.Errorf("encode job %s: %w", job.Id, err))
		}
		fmt.Fprintf(&lines, `{"v":%d,"op":"job","job":%s}`+"\n", jsonlRecordVersion, data) // a jsonlRecord
		encoded[i] = data
	}
	if err := appendOrUndo(w.appendFile, lines.Bytes()); err != nil {
		return w.stop(fmt.Errorf("write to log: %w", err))
	}

	// Keep the JSON for the next full write. All jobs go in under one lock, so a full write never has a finished
	// job without the jobs it kicked.
	if err := w.run.keepEncoded(jobs, encoded); err != nil {
		return w.stop(err)
	}

	// ckMu is taken while a full write is running. Leave that write to finish: the jobs are in the log, and the
	// first update after it finishes starts the next one.
	if !w.ckMu.TryLock() {
		return nil
	}

	// Take a snapshot and start a new log while we still hold appendMu, so no update can fall between the two.
	snap, err := w.startCheckpoint()
	if err != nil {
		w.ckMu.Unlock()
		return err
	}

	// Writing the snapshot to disk is the slow part, so it happens in the background. ckMu stays locked until it is
	// done.
	go func() {
		defer w.ckMu.Unlock()
		_ = w.finishCheckpoint(snap) // it also records the error, for the next call to return
	}()
	return nil
}

// appendOrUndo writes data to the end of the log. If the write fails, on a full disk for example, it cuts the
// file back to the size it had before. Otherwise the log could end in half a line, and the next start could not
// read it.
func appendOrUndo(f *os.File, data []byte) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return errors.Join(err, f.Truncate(info.Size()))
	}
	return nil
}

// stop records why saving stopped, so that every later write returns the same error, and returns it.
// The caller must hold appendMu.
func (w *JsonSerializer[OC, JC]) stop(err error) error {
	w.stopErr = err
	return err
}

// checkpoint does one full write from start to finish. The caller must hold ckMu.
func (w *JsonSerializer[OC, JC]) checkpoint() error {
	w.appendMu.Lock()
	snap, err := w.startCheckpoint()
	w.appendMu.Unlock()
	if err != nil {
		return err
	}
	return w.finishCheckpoint(snap)
}

// startCheckpoint is the quick first half of a full write: it takes a snapshot of the run and starts a new log.
// Every update in the old log is also in the snapshot, so the old log can go once the snapshot is on disk.
// The caller must hold ckMu and appendMu, and pass the snapshot to finishCheckpoint.
func (w *JsonSerializer[OC, JC]) startCheckpoint() (*savedRun, error) {
	if w.stopErr != nil {
		return nil, w.stopErr
	}
	snap, err := w.snapshotRun()
	if err != nil {
		return nil, w.stop(err)
	}
	// The current log becomes the old log. That name is free: the last full write deleted its old log, or it
	// failed and we never get here. There is no current log if no job has been updated yet.
	if w.appendFile != nil {
		if err := w.appendFile.Close(); err != nil {
			return nil, w.stop(fmt.Errorf("close log: %w", err))
		}
		w.appendFile = nil
		if err := os.Rename(w.appendPath, w.oldAppendPath); err != nil {
			return nil, w.stop(fmt.Errorf("set old log aside: %w", err))
		}
	}
	if err := w.openAppendIfNotOpen(); err != nil {
		return nil, w.stop(fmt.Errorf("start new log: %w", err))
	}
	return snap, nil
}

// finishCheckpoint is the slow second half of a full write: it writes the snapshot to the state file, then deletes
// the old log. If the write fails, both logs stay on disk for the next start to apply.
// The caller must hold ckMu but not appendMu, so that updates can be logged in the meantime.
func (w *JsonSerializer[OC, JC]) finishCheckpoint(snap *savedRun) error {
	err := w.writeCheckpointAtomic(snap)
	if err == nil {
		err = os.Remove(w.oldAppendPath)
		if os.IsNotExist(err) { // there was nothing in the log when this write started
			err = nil
		}
	}
	if err != nil {
		w.appendMu.Lock()
		defer w.appendMu.Unlock()
		return w.stop(fmt.Errorf("write state file: %w", err))
	}
	return nil
}

// snapshotRun returns what to write to the state file. It holds only JSON, so it can be written while the run
// changes. If no processor is running, it encodes the jobs again first, to save everything as it
// is now.
func (w *JsonSerializer[OC, JC]) snapshotRun() (*savedRun, error) {
	overall, err := encodeJSON(w.run.Overall)
	if err != nil {
		return nil, fmt.Errorf("encode Overall: %w", err)
	}
	w.run.m.Lock()
	defer w.run.m.Unlock()
	if !w.run.running {
		if err := w.run.encodeJobs(); err != nil {
			return nil, err
		}
	}
	return &savedRun{Name: w.run.Name, Jobs: maps.Clone(w.run.encoded), Overall: overall}, nil
}

// writeCheckpointAtomic writes snap to the state file. It writes a .tmp file and renames it over the state file
// at the end, so a crash at any point leaves either the previous state file or the new one, never half of one.
func (w *JsonSerializer[OC, JC]) writeCheckpointAtomic(snap *savedRun) error {
	tmpPath := w.checkpointPath + ".tmp"
	dir := filepath.Dir(w.checkpointPath)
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
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, w.checkpointPath); err != nil {
		return err
	}
	slog.Debug("checkpoint written", "file", w.checkpointPath)
	return nil
}

// Deserialize reads the run back from disk, including the logs, and saves that run from now on instead of the
// one it had. Pass the returned run to [Processor.Exec].
func (w *JsonSerializer[OC, JC]) Deserialize() (*Run[OC, JC], error) {
	// Hold both locks so that no file is renamed or deleted while we read.
	w.ckMu.Lock()
	defer w.ckMu.Unlock()
	w.appendMu.Lock()
	defer w.appendMu.Unlock()
	logs, err := w.listLogs()
	if err != nil {
		return nil, err
	}
	run, _, err := w.readStateFileAndLogs(logs)
	if err != nil {
		return nil, err
	}
	w.run = run
	return run, nil
}

var _ Serializer[any, any] = (*JsonSerializer[any, any])(nil)

// Close writes the whole run to the state file one last time and closes the log. Call it when the processor is
// done, or on SIGINT/SIGTERM. If the program is killed before it gets here, the next start applies the logs
// instead. It is safe to call twice, even at the same time: the second call waits for the first and returns the
// same result.
//
// If saving had already stopped because of an error, Close writes nothing and returns that error.
func (w *JsonSerializer[OC, JC]) Close() error {
	w.ckMu.Lock() // waits for a running full write
	defer w.ckMu.Unlock()

	// A state file with no jobs would look like a saved run at the next start, so don't create one.
	if w.hasSomethingToSave() {
		_ = w.checkpoint() // an error is also kept in stopErr, which is checked below
	}

	w.appendMu.Lock()
	defer w.appendMu.Unlock()
	if w.appendFile != nil {
		// Closing can't lose anything: updates that came in during the last full write are in the log on disk,
		// and the next start applies them.
		_ = w.appendFile.Close()
		w.appendFile = nil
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
	_, err := os.Stat(w.checkpointPath)
	return err == nil
}
