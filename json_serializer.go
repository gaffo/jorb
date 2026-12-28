// JSON run persistence: a write log plus full checkpoints, in the style of a database WAL.
//
// # Files (for a checkpoint path of run.json)
//
//   - run.json: the last full checkpoint, replaced atomically
//   - run.json.tmp: a full checkpoint still being written
//   - run.incremental.jsonl: the active write log, one line per job update
//   - run.incremental.sealed.NNNNNN.jsonl: a log covered by the checkpoint being written
//
// # Writing
//
// Opening a new run creates no files. Every [JsonSerializer.JobUpdate], including the first, appends to the
// active log. If a full checkpoint is being written, that is all it does.
// Otherwise the same update also copies the run in memory, seals the active log, starts a new one, and
// leaves a goroutine writing the copy to run.json.tmp, renaming it over run.json, and deleting the sealed
// logs it covers. A failed checkpoint keeps its sealed logs; an update after a backoff (1s doubling to 16s)
// tries again.
//
// # Durability
//
// An update is safe from the process crashing or being killed once JobUpdate returns, because the operating
// system has the data. The exception is a new run whose first full checkpoint has not finished: until
// run.json exists there is no run to resume, and the next open starts empty. Log appends are not synced to the drive, so a power failure or operating system
// crash can lose updates made since the last full checkpoint.
//
// # Recovery
//
// [NewJsonSerializer] loads run.json, then replays sealed logs in order, then the active log. A final line
// cut short by a crash is ignored. With no run.json there is no run to resume: leftover logs are
// deleted, and the returned [Run] is empty.
//
// # Shutdown
//
// Call [JsonSerializer.Close] to merge everything into run.json. Exiting without it is safe; the next
// open replays the logs.
package jorb

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const jsonlRecordVersion = 1

type jsonSerializerConfig struct {
	// MaxReplayLineBytes caps individual JSONL line size during replay (default 256MB if zero).
	MaxReplayLineBytes int
}

// JsonSerializer implements [Serializer] with a write log plus full checkpoints.
// Construct with [NewJsonSerializer]; the returned *Run must be the same instance passed to [Processor.Exec].
type JsonSerializer[OC, JC any] struct {
	checkpointPath string
	dir            string
	stem           string
	appendPath     string

	cfg jsonSerializerConfig

	run *Run[OC, JC]

	// mu guards the fields below. It is held for appends and the in-memory copy, never while a full
	// checkpoint is written. Lock order: mu, run.m.
	mu         sync.Mutex
	idle       *sync.Cond // signaled when writing becomes false
	writing    bool       // a full checkpoint is being written
	appendFile *os.File
	sealed     []string // sealed logs, oldest first
	sealSeq    uint64
	hasBase    bool // checkpointPath holds a full checkpoint
	closed     bool
	lastErr    error // result of the last checkpoint
	backoff    time.Duration
	retryAt    time.Time
}

// incrementalStemPaths derives sibling JSONL paths from the checkpoint file path.
// For checkpoint `.../run.json` → active `.../run.incremental.jsonl`, sealed `.../run.incremental.sealed.%06d.jsonl`.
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

func sealedIncrementalPath(dir, stem string, seq uint64) string {
	return filepath.Join(dir, fmt.Sprintf("%s.incremental.sealed.%06d.jsonl", stem, seq))
}

// NewJsonSerializer loads the last checkpoint and replays its logs, returning the store and the restored Run.
// When there is no checkpoint the Run is empty, and nothing is written until the first job update.
func NewJsonSerializer[OC, JC any](checkpointPath string) (*JsonSerializer[OC, JC], *Run[OC, JC], error) {
	dir, stem, appendPath := incrementalStemPaths(checkpointPath)
	if err := os.MkdirAll(dir, 0600); err != nil {
		return nil, nil, err
	}

	w := &JsonSerializer[OC, JC]{
		checkpointPath: checkpointPath,
		dir:            dir,
		stem:           stem,
		appendPath:     appendPath,
	}
	w.idle = sync.NewCond(&w.mu)

	if err := recoverCheckpointAtomic(checkpointPath); err != nil {
		return nil, nil, err
	}

	run, maxSeq, err := w.loadCheckpointAndReplay()
	if err != nil {
		return nil, nil, err
	}
	w.run = run
	w.sealSeq = maxSeq
	if w.sealed, _, err = w.listSealedSegments(); err != nil {
		return nil, nil, err
	}

	if !w.hasBase {
		// With no checkpoint there is no run for leftover logs to belong to.
		if err := removeLogs(append(w.sealed, w.appendPath)); err != nil {
			return nil, nil, err
		}
		w.sealed, w.sealSeq = nil, 0
	}

	// Never append to a log from an earlier process: its last line may be cut short.
	if err := w.sealAppendLocked(); err != nil {
		return nil, nil, err
	}

	return w, run, nil
}

// recoverCheckpointAtomic clears an unfinished checkpoint. The rename over checkpointPath is atomic, so a
// .tmp file is always an unfinished write and never the only good copy. A .old file is left by earlier
// versions and is restored only when there is no checkpoint.
func recoverCheckpointAtomic(checkpointPath string) error {
	if err := os.Remove(checkpointPath + ".tmp"); err != nil && !os.IsNotExist(err) {
		return err
	}
	oldPath := checkpointPath + ".old"
	_, err := os.Stat(checkpointPath)
	if err == nil {
		_ = os.Remove(oldPath)
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(oldPath, checkpointPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("recover checkpoint from old: %w", err)
	}
	return nil
}

func (w *JsonSerializer[OC, JC]) loadCheckpointAndReplay() (*Run[OC, JC], uint64, error) {
	sealed, maxSeq, err := w.listSealedSegments()
	if err != nil {
		return nil, 0, err
	}

	data, err := os.ReadFile(w.checkpointPath)
	if os.IsNotExist(err) {
		var oc OC
		return NewRun[OC, JC]("default", oc), maxSeq, nil
	}
	if err != nil {
		return nil, 0, err
	}
	run := &Run[OC, JC]{}
	if err := json.Unmarshal(data, run); err != nil {
		return nil, 0, fmt.Errorf("load %s: %w", w.checkpointPath, err)
	}
	if run.Jobs == nil {
		run.Jobs = map[string]Job[JC]{}
	}
	run.Init()
	w.hasBase = true

	maxLineBytes := w.cfg.MaxReplayLineBytes
	if maxLineBytes == 0 {
		maxLineBytes = 256 << 20 // 256MB default
	}
	for _, path := range sealed {
		if err := replayJSONLFile(path, run, maxLineBytes); err != nil {
			return nil, 0, fmt.Errorf("replay %s: %w", path, err)
		}
	}
	if _, err := os.Stat(w.appendPath); err == nil {
		if err := replayJSONLFile(w.appendPath, run, maxLineBytes); err != nil {
			return nil, 0, fmt.Errorf("replay active append log: %w", err)
		}
	}

	return run, maxSeq, nil
}

func (w *JsonSerializer[OC, JC]) listSealedSegments() ([]string, uint64, error) {
	// Include older on-disk segment names so existing state directories still replay.
	patterns := []string{
		filepath.Join(w.dir, w.stem+".incremental.sealed.*.jsonl"),
	}
	seen := map[string]struct{}{}
	var matches []string
	for _, pattern := range patterns {
		m, err := filepath.Glob(pattern)
		if err != nil {
			return nil, 0, err
		}
		for _, path := range m {
			if _, ok := seen[path]; ok {
				continue
			}
			seen[path] = struct{}{}
			matches = append(matches, path)
		}
	}
	type pair struct {
		seq  uint64
		path string
	}
	var pairs []pair
	var max uint64
	for _, m := range matches {
		seq, ok := parseSealedSeq(filepath.Base(m))
		if !ok {
			continue
		}
		pairs = append(pairs, pair{seq, m})
		if seq > max {
			max = seq
		}
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].seq < pairs[j].seq })
	out := make([]string, len(pairs))
	for i := range pairs {
		out[i] = pairs[i].path
	}
	return out, max, nil
}

func parseSealedSeq(base string) (uint64, bool) {
	const inc = ".incremental.sealed."
	if !strings.Contains(base, inc) {
		return 0, false
	}
	i := strings.Index(base, inc)
	rest := base[i+len(inc):]
	j := strings.IndexByte(rest, '.')
	if j < 0 {
		return 0, false
	}
	n, err := strconv.ParseUint(rest[:j], 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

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
	var badLine error
	for sc.Scan() {
		lineNum++
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if badLine != nil {
			return badLine
		}
		if err := applyJSONLLine[OC, JC](line, run); err != nil {
			badLine = fmt.Errorf("line %d: %w", lineNum, err)
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if badLine != nil {
		// Only a last line without its newline is a write cut short by a crash.
		last := make([]byte, 1)
		if _, err := f.Seek(-1, io.SeekEnd); err != nil {
			return err
		}
		if _, err := io.ReadFull(f, last); err != nil {
			return err
		}
		if last[0] == '\n' {
			return badLine
		}
		slog.Warn("ignoring incomplete last line in write log", "file", path, "err", badLine)
	}
	return nil
}

func applyJSONLLine[OC, JC any](line []byte, run *Run[OC, JC]) error {
	var rec struct {
		V   int     `json:"v"`
		Op  string  `json:"op"`
		Job Job[JC] `json:"job"`
	}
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

// JobUpdate appends the job to the write log and, if no full checkpoint is being written, starts one in the
// background. It never waits for a checkpoint. If the first checkpoint of a new run failed, updates return
// that error, because without it the log cannot be resumed.
func (w *JsonSerializer[OC, JC]) JobUpdate(job Job[JC]) error {
	var line bytes.Buffer
	enc := json.NewEncoder(&line)
	enc.SetEscapeHTML(false)
	rec := struct {
		V   int     `json:"v"`
		Op  string  `json:"op"`
		Job Job[JC] `json:"job"`
	}{V: jsonlRecordVersion, Op: "job", Job: job}
	if err := enc.Encode(rec); err != nil {
		return err
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("json serializer closed")
	}
	if !w.hasBase && w.lastErr != nil {
		return fmt.Errorf("first checkpoint: %w", w.lastErr)
	}

	if err := w.openAppendLocked(); err != nil {
		return err
	}
	if _, err := w.appendFile.Write(line.Bytes()); err != nil {
		return err
	}
	if w.writing || time.Now().Before(w.retryAt) {
		return nil
	}
	snap, err := w.swapLocked()
	if err != nil {
		w.checkpointFailedLocked(err) // the update itself is already in the log
		return nil
	}
	covered := len(w.sealed)
	go func() {
		err := w.writeCheckpointAtomic(snap)
		w.mu.Lock()
		defer w.mu.Unlock()
		_ = w.finishLocked(covered, err)
	}()
	return nil
}

func (w *JsonSerializer[OC, JC]) openAppendLocked() error {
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

// sealAppendLocked closes the active log and renames it to the next sealed segment. An empty log is reused.
func (w *JsonSerializer[OC, JC]) sealAppendLocked() error {
	fi, err := os.Stat(w.appendPath)
	if os.IsNotExist(err) || (err == nil && fi.Size() == 0) {
		return nil
	}
	if err != nil {
		return err
	}
	if w.appendFile != nil {
		if err := w.appendFile.Close(); err != nil {
			slog.Error("failed to close write log", "err", err)
		}
		w.appendFile = nil
	}
	sealedPath := sealedIncrementalPath(w.dir, w.stem, w.sealSeq+1)
	if err := os.Rename(w.appendPath, sealedPath); err != nil {
		return fmt.Errorf("seal write log: %w", err)
	}
	w.sealed = append(w.sealed, sealedPath)
	w.sealSeq++
	return nil
}

// swapLocked copies the run and starts a new log. The copy covers every log in w.sealed. On success a
// checkpoint is in progress and the caller must end it with finishLocked.
func (w *JsonSerializer[OC, JC]) swapLocked() (*Run[OC, JC], error) {
	if err := w.sealAppendLocked(); err != nil {
		return nil, err
	}
	if err := w.openAppendLocked(); err != nil {
		return nil, err
	}
	w.writing = true
	return w.snapshotRun(), nil
}

// finishLocked ends a checkpoint that covers the oldest covered sealed logs, given the result of writing it.
func (w *JsonSerializer[OC, JC]) finishLocked(covered int, err error) error {
	w.writing = false
	w.idle.Broadcast()
	if err == nil {
		w.hasBase = true
		err = removeLogs(w.sealed[:covered])
	}
	if err != nil {
		w.checkpointFailedLocked(err)
		return err
	}
	w.sealed = w.sealed[covered:]
	w.lastErr, w.backoff, w.retryAt = nil, 0, time.Time{}
	return nil
}

func (w *JsonSerializer[OC, JC]) checkpointFailedLocked(err error) {
	w.lastErr = err
	w.backoff = min(max(w.backoff*2, time.Second), 16*time.Second)
	w.retryAt = time.Now().Add(w.backoff)
	slog.Error("checkpoint failed, backing off", "err", err, "backoff", w.backoff)
}

func (w *JsonSerializer[OC, JC]) waitIdleLocked() {
	for w.writing {
		w.idle.Wait()
	}
}

// checkpointLocked waits for any checkpoint in progress, then writes one and waits for it. It releases w.mu
// while writing.
func (w *JsonSerializer[OC, JC]) checkpointLocked() error {
	w.waitIdleLocked()
	snap, err := w.swapLocked()
	if err != nil {
		return err
	}
	covered := len(w.sealed)
	w.mu.Unlock()
	err = w.writeCheckpointAtomic(snap)
	w.mu.Lock()
	return w.finishLocked(covered, err)
}

// CheckpointSync writes a full checkpoint and returns when it is on disk.
func (w *JsonSerializer[OC, JC]) CheckpointSync() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.checkpointLocked()
}

func removeLogs(paths []string) error {
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (w *JsonSerializer[OC, JC]) snapshotRun() *Run[OC, JC] {
	w.run.m.Lock()
	defer w.run.m.Unlock()
	jobs := make(map[string]Job[JC], len(w.run.Jobs))
	for k, v := range w.run.Jobs {
		jobs[k] = v
	}
	return &Run[OC, JC]{
		Name:    w.run.Name,
		Jobs:    jobs,
		Overall: w.run.Overall,
	}
}

func (w *JsonSerializer[OC, JC]) writeCheckpointAtomic(run *Run[OC, JC]) error {
	tmpPath := w.checkpointPath + ".tmp"
	dir := filepath.Dir(w.checkpointPath)
	if err := os.MkdirAll(dir, 0600); err != nil {
		return err
	}
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(run); err != nil {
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

// Deserialize reloads checkpoint + JSONL segments from disk and replaces the store's live [Run] (same
// pointer the processor must use with [Processor.Exec] so appends snapshot the right in-memory state).
func (w *JsonSerializer[OC, JC]) Deserialize() (*Run[OC, JC], error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.waitIdleLocked()
	run, _, err := w.loadCheckpointAndReplay()
	if err != nil {
		return nil, err
	}
	w.run = run
	return run, nil
}

var _ Serializer[any, any] = (*JsonSerializer[any, any])(nil)

// Close waits for any checkpoint in progress, writes a final one, and closes the write log. It writes
// nothing if the run has no jobs and was never saved. Call it after processing completes or on
// SIGINT/SIGTERM.
func (w *JsonSerializer[OC, JC]) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	w.waitIdleLocked()

	w.run.m.Lock()
	save := w.hasBase || len(w.run.Jobs) > 0
	w.run.m.Unlock()

	var err error
	if save {
		if err = w.checkpointLocked(); err != nil {
			err = fmt.Errorf("final checkpoint on close: %w", err)
		}
	}
	if w.appendFile != nil {
		err = errors.Join(err, w.appendFile.Close())
		w.appendFile = nil
	}
	return err
}
