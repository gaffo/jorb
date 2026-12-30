package jorb

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// These tests protect the format of the files jorb keeps on disk. People resume runs after upgrading jorb,
// and sometimes go back to the older version, so each version must read the files of the others.
//
// wireDir holds files written by the released version it is named after. If a test here fails, the format has
// changed. AGENTS.md says what to do then.
const wireDir = "testdata/wire/v0.0.18"

const (
	checkpointFile = "run.json"
	logFile        = "run.incremental.jsonl"
	// A checkpoint renames the log to this before it starts, and deletes it once the checkpoint is saved.
	setAsideFile = "run.incremental.sealed.000001.jsonl"
)

type wireOverall struct {
	Bucket string
	Limit  int
}

type wireJob struct {
	Name  string
	Count int
	Tags  []string
	Inner *wireOverall `json:"inner,omitempty"`
}

type wireSerializer = JsonSerializer[wireOverall, wireJob]

var wireOC = wireOverall{Bucket: "a<b>&c", Limit: 7}

// wireJobs returns the jobs saved in the checkpoint and in the log of wireDir. They include a newly kicked job
// that has no time yet, a job that is updated twice after the checkpoint, errors from failed attempts, times
// in UTC and in a local time zone, and text that JSON encoders may escape.
func wireJobs() (checkpoint, log []Job[wireJob]) {
	utc := time.Date(2026, 1, 2, 3, 4, 5, 678_000_000, time.UTC)
	local := utc.In(time.FixedZone("", -8*60*60))
	noErrors := map[string][]string{}

	checkpoint = []Job[wireJob]{
		{Id: "aaaa1111", C: wireJob{Name: "waiting <&> \"q\" é", Count: 1, Tags: []string{"x", "y"}}, State: TRIGGER_STATE_NEW, StateErrors: map[string][]string{TRIGGER_STATE_NEW: {"timed out <1s>"}}, LastUpdate: &local},
		{Id: "bbbb2222", C: wireJob{Name: "just added"}, State: TRIGGER_STATE_NEW, StateErrors: noErrors, LastUpdate: &utc},
	}
	log = []Job[wireJob]{
		{Id: "bbbb2222->0", C: wireJob{Name: "kicked", Count: 4}, State: "child", StateErrors: noErrors},
		{Id: "bbbb2222", C: wireJob{Name: "halfway", Count: 2}, State: "step2", StateErrors: noErrors, LastUpdate: &local},
		{Id: "bbbb2222", C: wireJob{Name: "finished <&>", Count: 3, Inner: &wireOverall{Bucket: "b", Limit: 1}}, State: "done", StateErrors: map[string][]string{"step2": {"first try", "second try"}}, LastUpdate: &local},
	}
	return checkpoint, log
}

func openWireRun(t *testing.T, dir string) (*wireSerializer, *Run[wireOverall, wireJob]) {
	t.Helper()
	ws, r, err := NewJsonSerializer[wireOverall, wireJob](filepath.Join(dir, checkpointFile))
	require.NoError(t, err)
	return ws, r
}

// saveWireCheckpoint saves a run in dir that holds the checkpoint jobs, and opens it again. Closing the run
// is what writes the checkpoint.
func saveWireCheckpoint(t *testing.T, dir string) *wireSerializer {
	t.Helper()
	ws, r := openWireRun(t, dir)
	checkpoint, _ := wireJobs()
	r.m.Lock()
	r.Name, r.Overall = "wire", wireOC
	for _, j := range checkpoint {
		r.Jobs[j.Id] = j
	}
	r.m.Unlock()
	require.NoError(t, ws.Close())
	ws, _ = openWireRun(t, dir)
	return ws
}

// TestWireFormat_Generate writes the files in wireDir. It only runs when WIRE_FORMAT_OUT names a folder, and
// is meant to be run inside a checkout of a released version, so that the released code writes the files.
func TestWireFormat_Generate(t *testing.T) {
	out := os.Getenv("WIRE_FORMAT_OUT")
	if out == "" {
		t.Skip("WIRE_FORMAT_OUT is not set")
	}
	dir := t.TempDir()
	ws := saveWireCheckpoint(t, dir)
	_, log := wireJobs()
	for _, j := range log {
		require.NoError(t, ws.JobUpdate(j))
	}
	copyFile(t, filepath.Join(dir, checkpointFile), filepath.Join(out, checkpointFile))
	copyFile(t, filepath.Join(dir, logFile), filepath.Join(out, logFile))
	require.NoError(t, ws.Close())
}

// TestWireFormat_ReadsReleasedFiles opens the released checkpoint with the released log split in two, the older
// part set aside, and checks that every job comes back in its newest state. One job is only in the older part,
// and another is in both, so skipping a log or reading them in the wrong order fails.
func TestWireFormat_ReadsReleasedFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	copyFile(t, filepath.Join(wireDir, checkpointFile), filepath.Join(dir, checkpointFile))
	lines := readLines(filepath.Join(wireDir, logFile))
	require.Len(t, lines, 3)
	older, newer := bytes.Join(lines[:2], []byte("\n")), lines[2]
	require.NoError(t, os.WriteFile(filepath.Join(dir, setAsideFile), older, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, logFile), newer, 0600))
	ws, got := openWireRun(t, dir)
	require.NoError(t, ws.Close())

	require.Equal(t, "wire", got.Name)
	require.Equal(t, wireOC, got.Overall)
	require.Len(t, got.Jobs, 3)
	checkpoint, log := wireJobs()

	// Times of jobs in a log are not compared, because v0.0.18 sets them to now when it loads a log.
	waiting := got.Jobs[checkpoint[0].Id]
	require.NotNil(t, waiting.LastUpdate)
	require.Equal(t, checkpoint[0].LastUpdate.Format(time.RFC3339Nano), waiting.LastUpdate.Format(time.RFC3339Nano))
	for _, want := range []Job[wireJob]{checkpoint[0], log[0], log[2]} {
		job := got.Jobs[want.Id]
		job.LastUpdate, want.LastUpdate = nil, nil
		require.Equal(t, want, job)
	}
}

// TestWireFormat_WritesReleasedFormat saves the same jobs with the current code and checks that it writes the
// same JSON, under the same file names, as the released version did.
func TestWireFormat_WritesReleasedFormat(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ws := saveWireCheckpoint(t, dir)
	t.Cleanup(func() { _ = ws.Close() })
	want, err := os.ReadFile(filepath.Join(wireDir, checkpointFile))
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(dir, checkpointFile))
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(got))

	_, log := wireJobs()
	wantLines := readLines(filepath.Join(wireDir, logFile))
	require.Len(t, wantLines, len(log))
	for i, j := range log {
		lines := untilLogged(t, func() string {
			require.NoError(t, ws.JobUpdate(j))
			return filepath.Join(dir, logFile)
		})
		require.JSONEq(t, string(wantLines[i]), string(lines[len(lines)-1]))
	}
}

// TestWireFormat_SetAsideLogName checks the name a log is given while a checkpoint is being saved. v0.0.18 only
// loads set-aside logs named run.incremental.sealed.<number>.jsonl and ignores any other name without an error.
//
// A folder in the place of the checkpoint's temporary file makes every checkpoint fail after the log has been
// set aside, which leaves the log there to look at.
func TestWireFormat_SetAsideLogName(t *testing.T) {
	t.Parallel()

	_, log := wireJobs()
	lines := untilLogged(t, func() string {
		dir := t.TempDir()
		ws := saveWireCheckpoint(t, dir)
		require.NoError(t, os.Mkdir(filepath.Join(dir, checkpointFile+".tmp"), 0700))
		require.NoError(t, ws.JobUpdate(log[0]))
		require.Error(t, ws.Close())
		return filepath.Join(dir, setAsideFile)
	})
	require.JSONEq(t, string(readLines(filepath.Join(wireDir, logFile))[0]), string(lines[0]))
}

// TestWireFormat_KickedJobRecords checks how the processor logs a job together with a job it kicked. v0.0.18
// refuses to open a run if any line in the log has another version or op.
func TestWireFormat_KickedJobRecords(t *testing.T) {
	t.Parallel()

	kick := func(ctx context.Context, ac struct{}, oc wireOverall, jc wireJob) (wireJob, string, []KickRequest[wireJob], error) {
		return jc, "done", []KickRequest[wireJob]{{C: jc, State: "done"}}, nil
	}
	states := []State[struct{}, wireOverall, wireJob]{{TriggerState: TRIGGER_STATE_NEW, Concurrency: 1, Exec: kick}, {TriggerState: "done", Terminal: true}}
	lines := untilLogged(t, func() string {
		dir := t.TempDir()
		ws, r := openWireRun(t, dir)
		r.AddJob(wireJob{})
		// With a folder in place of the .tmp file, run.json can't be rewritten and the set-aside log is not deleted.
		require.NoError(t, os.Mkdir(filepath.Join(dir, checkpointFile+".tmp"), 0700))
		p, err := NewProcessor(struct{}{}, states, ws, nil)
		require.NoError(t, err)
		require.NoError(t, p.Exec(context.Background(), r))
		require.Error(t, ws.Close())
		return filepath.Join(dir, setAsideFile)
	})
	require.Len(t, lines, 2)
	for _, line := range lines {
		var record struct {
			V  int
			Op string
		}
		require.NoError(t, json.Unmarshal(line, &record))
		require.Equal(t, 1, record.V, string(line))
		require.Equal(t, "job", record.Op, string(line))
	}
}

// untilLogged calls write, which saves something and returns the path of a log, and returns the lines in that
// log. A checkpoint can empty or move the log at any time, so it tries again if there are none.
func untilLogged(t *testing.T, write func() string) [][]byte {
	t.Helper()
	for attempt := 0; attempt < 50; attempt++ {
		if lines := readLines(write()); len(lines) > 0 {
			return lines
		}
	}
	require.Fail(t, "the log was missing or empty every time")
	return nil
}

// readLines returns the lines of a file without the empty ones, or none if the file cannot be read.
func readLines(path string) [][]byte {
	data, _ := os.ReadFile(path)
	return bytes.FieldsFunc(data, func(r rune) bool { return r == '\n' })
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(to, data, 0644))
}
