package jorb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// These tests protect the format of the files jorb keeps on disk. People resume runs after upgrading jorb,
// and sometimes go back to the older version, so each version must read the files of the others.
//
// wireDir holds files written by the released version it is named after. If a test here fails, the change
// being tested breaks files that people already have. AGENTS.md says what to do then.
const wireDir = "testdata/wire/v0.0.18"

const (
	checkpointFile     = "run.json"
	logFile            = "run.incremental.jsonl"
	firstSetAsideFile  = "run.incremental.sealed.000001.jsonl"
	secondSetAsideFile = "run.incremental.sealed.000002.jsonl"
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

var wireOC = wireOverall{Bucket: "a<b>&c", Limit: 7}

// wireJobs returns the jobs saved in each file of wireDir. Job bbbb2222 is in all of them, one step further
// each time, so the state it is restored in shows which file was read last.
//
// Between them the jobs cover what a real run saves: errors from failed attempts, times in UTC and in a local
// time zone, a newly kicked job that has no time yet, and text that JSON encoders may escape.
func wireJobs() map[string][]Job[wireJob] {
	utc := time.Date(2026, 1, 2, 3, 4, 5, 678_000_000, time.UTC)
	local := utc.In(time.FixedZone("", -8*60*60))
	noErrors := map[string][]string{}

	return map[string][]Job[wireJob]{
		checkpointFile: {
			{Id: "aaaa1111", C: wireJob{Name: "waiting <&> \"q\" é", Count: 1, Tags: []string{"x", "y"}}, State: TRIGGER_STATE_NEW, StateErrors: map[string][]string{TRIGGER_STATE_NEW: {"timed out <1s>"}}, LastUpdate: &local},
			{Id: "bbbb2222", C: wireJob{Name: "just added"}, State: TRIGGER_STATE_NEW, StateErrors: noErrors, LastUpdate: &utc},
		},
		firstSetAsideFile: {
			{Id: "bbbb2222", C: wireJob{Name: "first step", Count: 1}, State: "step1", StateErrors: noErrors, LastUpdate: &local},
		},
		secondSetAsideFile: {
			{Id: "bbbb2222", C: wireJob{Name: "second step", Count: 2}, State: "step2", StateErrors: noErrors, LastUpdate: &local},
		},
		logFile: {
			{Id: "bbbb2222", C: wireJob{Name: "finished <&>", Count: 3, Inner: &wireOverall{Bucket: "b", Limit: 1}}, State: "done", StateErrors: map[string][]string{"step2": {"first try", "second try"}}, LastUpdate: &local},
			{Id: "bbbb2222->0", C: wireJob{Name: "kicked", Count: 4}, State: "child", StateErrors: noErrors},
		},
	}
}

// saveWireCheckpoint creates a run in dir with the jobs that belong in the checkpoint file, and closes it.
// Closing a run writes its checkpoint and leaves no log behind.
func saveWireCheckpoint(t *testing.T, dir string) {
	t.Helper()
	ws, r, err := NewJsonSerializer[wireOverall, wireJob](filepath.Join(dir, checkpointFile))
	require.NoError(t, err)
	r.Name = "wire"
	r.Overall = wireOC
	for _, j := range wireJobs()[checkpointFile] {
		r.Jobs[j.Id] = j
	}
	require.NoError(t, ws.Close())
}

// TestWireFormat_Generate writes the files in wireDir. It only runs when WIRE_FORMAT_OUT names a folder, and
// is meant to be run inside a checkout of a released version, so that the released code writes the files.
//
// Each log is written as the current log and then saved under its final name, which is all that setting a log
// aside does to it.
func TestWireFormat_Generate(t *testing.T) {
	out := os.Getenv("WIRE_FORMAT_OUT")
	if out == "" {
		t.Skip("WIRE_FORMAT_OUT is not set")
	}
	dir := t.TempDir()
	saveWireCheckpoint(t, dir)
	copyFile(t, filepath.Join(dir, checkpointFile), filepath.Join(out, checkpointFile))
	for _, name := range []string{firstSetAsideFile, secondSetAsideFile, logFile} {
		ws, _, err := NewJsonSerializer[wireOverall, wireJob](filepath.Join(dir, checkpointFile))
		require.NoError(t, err)
		for _, j := range wireJobs()[name] {
			require.NoError(t, ws.JobUpdate(j))
		}
		copyFile(t, filepath.Join(dir, logFile), filepath.Join(out, name))
		require.NoError(t, ws.Close()) // removes the log, so the next one starts empty
	}
}

// TestWireFormat_ReadsReleasedFiles opens a released checkpoint together with different sets of logs, and
// checks that every job comes back in its newest state. A crash during a checkpoint leaves one set-aside log;
// v0.0.18 also accepts several, in the order of their numbers.
func TestWireFormat_ReadsReleasedFiles(t *testing.T) {
	t.Parallel()

	type file struct{ from, to string }
	tests := []struct {
		name  string
		files []file // in the order they must be applied
	}{
		{"checkpoint and log", []file{{checkpointFile, checkpointFile}, {logFile, logFile}}},
		{"stopped during a checkpoint", []file{{checkpointFile, checkpointFile}, {logFile, firstSetAsideFile}}},
		{"two set-aside logs", []file{{checkpointFile, checkpointFile}, {firstSetAsideFile, firstSetAsideFile}, {secondSetAsideFile, secondSetAsideFile}}},
		{"two set-aside logs and a log", []file{{checkpointFile, checkpointFile}, {firstSetAsideFile, firstSetAsideFile}, {secondSetAsideFile, secondSetAsideFile}, {logFile, logFile}}},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			want := map[string]Job[wireJob]{}
			fromLog := map[string]bool{}
			for _, f := range tt.files {
				copyFile(t, filepath.Join(wireDir, f.from), filepath.Join(dir, f.to))
				for _, j := range wireJobs()[f.from] {
					want[j.Id] = j
					fromLog[j.Id] = f.from != checkpointFile
				}
			}

			ws, got, err := NewJsonSerializer[wireOverall, wireJob](filepath.Join(dir, checkpointFile))
			require.NoError(t, err)
			require.NoError(t, ws.Close())

			require.Equal(t, "wire", got.Name)
			require.Equal(t, wireOC, got.Overall)
			require.Len(t, got.Jobs, len(want))
			for id, w := range want {
				g := got.Jobs[id]
				require.NotNil(t, g.LastUpdate, id)
				// Loading a job from a log sets its time to now, so only the others keep the saved time.
				if !fromLog[id] {
					require.Equal(t, w.LastUpdate.Format(time.RFC3339Nano), g.LastUpdate.Format(time.RFC3339Nano), id)
				}
				g.LastUpdate, w.LastUpdate = nil, nil
				require.Equal(t, w, g)
			}
		})
	}
}

// TestWireFormat_WritesReleasedFormat saves the same jobs with the current code and checks that it writes the
// same JSON, under the same file names, as the released version did.
func TestWireFormat_WritesReleasedFormat(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	saveWireCheckpoint(t, dir)
	want, err := os.ReadFile(filepath.Join(wireDir, checkpointFile))
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(dir, checkpointFile))
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(got))

	ws, _, err := NewJsonSerializer[wireOverall, wireJob](filepath.Join(dir, checkpointFile))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })
	for _, name := range []string{firstSetAsideFile, secondSetAsideFile, logFile} {
		jobs := wireJobs()[name]
		wantLines := readLines(t, filepath.Join(wireDir, name))
		require.Len(t, wantLines, len(jobs), name)
		for i, j := range jobs {
			lines := untilLogged(t, func() string {
				require.NoError(t, ws.JobUpdate(j))
				return filepath.Join(dir, logFile)
			})
			require.JSONEq(t, string(wantLines[i]), string(lines[len(lines)-1]), name)
		}
	}
}

// TestWireFormat_RealRunUsesOnlyKnownFields runs jobs through a processor, including one that fails and is
// retried and some that kick others, and checks the names of all fields in the files that leaves behind. This
// catches fields that are only written in some situations and so are missing from the released files.
func TestWireFormat_RealRunUsesOnlyKnownFields(t *testing.T) {
	t.Parallel()

	const failOnce = -1
	states := []State[struct{}, wireOverall, wireJob]{
		{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  1,
			Exec: func(ctx context.Context, ac struct{}, oc wireOverall, jc wireJob) (wireJob, string, []KickRequest[wireJob], error) {
				if jc.Count == failOnce {
					jc.Count = 0
					return jc, TRIGGER_STATE_NEW, nil, errors.New("failed once")
				}
				return jc, "done", []KickRequest[wireJob]{{C: jc, State: "done"}, {C: jc, State: "done"}}, nil
			},
		},
		{TriggerState: "done", Terminal: true},
	}

	var dir string
	var ws *JsonSerializer[wireOverall, wireJob]
	lines := untilLogged(t, func() string {
		if ws != nil {
			require.NoError(t, ws.Close()) // from the previous attempt
		}
		dir = t.TempDir()
		var r *Run[wireOverall, wireJob]
		var err error
		ws, r, err = NewJsonSerializer[wireOverall, wireJob](filepath.Join(dir, checkpointFile))
		require.NoError(t, err)
		r.AddJob(wireJob{Count: failOnce})
		for i := 0; i < 10; i++ {
			r.AddJob(wireJob{Count: i})
		}
		p, err := NewProcessor(struct{}{}, states, ws, nil)
		require.NoError(t, err)
		require.NoError(t, p.Exec(context.Background(), r))
		return filepath.Join(dir, logFile)
	})
	for _, line := range lines {
		record := requireFields(t, line, "v", "op", "job")
		require.Equal(t, "1", string(record["v"]), string(line))
		require.Equal(t, `"job"`, string(record["op"]), string(line))
		requireJobFields(t, record["job"])
	}

	require.NoError(t, ws.Close())
	data, err := os.ReadFile(filepath.Join(dir, checkpointFile))
	require.NoError(t, err)
	run := requireFields(t, data, "Name", "Jobs", "Overall")
	var jobs map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(run["Jobs"], &jobs))
	require.Len(t, jobs, 33, "11 jobs that kicked 2 each")
	for _, job := range jobs {
		requireJobFields(t, job)
	}
	require.Contains(t, string(data), "failed once")
}

func requireJobFields(t *testing.T, job []byte) {
	t.Helper()
	requireFields(t, job, "Id", "C", "State", "StateErrors", "LastUpdate")
}

// requireFields checks that object is a JSON object with exactly the given field names, and returns the
// undecoded value of each.
func requireFields(t *testing.T, object []byte, want ...string) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(object, &fields))
	got := make([]string, 0, len(fields))
	for name := range fields {
		got = append(got, name)
	}
	require.ElementsMatch(t, want, got, string(object))
	return fields
}

// untilLogged calls write, which saves something and returns the path of the log, and returns the lines in
// that log. A checkpoint can empty the log at any time, including between saving and reading, so it tries
// again if the log is empty.
func untilLogged(t *testing.T, write func() string) [][]byte {
	t.Helper()
	for attempt := 0; attempt < 50; attempt++ {
		if lines := readLines(t, write()); len(lines) > 0 {
			return lines
		}
	}
	require.Fail(t, "the log was empty every time")
	return nil
}

// readLines returns the lines of a file without the empty ones.
func readLines(t *testing.T, path string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return bytes.FieldsFunc(data, func(r rune) bool { return r == '\n' })
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(to, data, 0644))
}
