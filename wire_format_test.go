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

// testdata/wire holds files written by a released jorb (see the directory name). People resume runs across
// upgrades, so every release must read them, and must keep writing the same format so a run can also go back.
//
// If one of these tests fails, the change breaks files already on disk. Do not edit the existing files to
// make it pass: that is a breaking change and needs a deliberate decision.
const wireDir = "testdata/wire/v0.0.18"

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

func wireTime() *time.Time {
	t := time.Date(2026, 1, 2, 3, 4, 5, 678_000_000, time.UTC)
	return &t
}

var wireOC = wireOverall{Bucket: "a<b>&c", Limit: 7}

// Jobs in the checkpoint.
func wireCheckpointJobs() []Job[wireJob] {
	return []Job[wireJob]{
		{Id: "aaaa1111", C: wireJob{Name: "waiting <&> \"q\" é", Count: 1, Tags: []string{"x", "y"}}, State: TRIGGER_STATE_NEW, StateErrors: map[string][]string{}, LastUpdate: wireTime()},
		{Id: "bbbb2222", C: wireJob{Name: "overwritten by the log"}, State: TRIGGER_STATE_NEW, StateErrors: map[string][]string{}, LastUpdate: wireTime()},
	}
}

// Jobs in the write log, newer than the checkpoint.
func wireLogJobs() []Job[wireJob] {
	return []Job[wireJob]{
		{Id: "bbbb2222", C: wireJob{Name: "finished <&>", Count: 2, Inner: &wireOverall{Bucket: "b", Limit: 1}}, State: "done", StateErrors: map[string][]string{TRIGGER_STATE_NEW: {"first try", "second try"}}, LastUpdate: wireTime()},
		{Id: "bbbb2222->0", C: wireJob{Name: "kicked", Count: 3}, State: "child", StateErrors: map[string][]string{}, LastUpdate: wireTime()},
	}
}

func nonEmptyLines(t *testing.T, path string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var out [][]byte
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(line) > 0 {
			out = append(out, line)
		}
	}
	return out
}

func TestWireFormat_ReadsReleasedFiles(t *testing.T) {
	t.Parallel()

	// The active log and a sealed log hold the same records; a crash during a checkpoint leaves the sealed one.
	for _, logName := range []string{"run.incremental.jsonl", "run.incremental.sealed.000001.jsonl"} {
		dir := t.TempDir()
		for src, dst := range map[string]string{"run.json": "run.json", "run.incremental.jsonl": logName} {
			data, err := os.ReadFile(filepath.Join(wireDir, src))
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, dst), data, 0600))
		}
		ws, got, err := NewJsonSerializer[wireOverall, wireJob](filepath.Join(dir, "run.json"))
		require.NoError(t, err, logName)
		require.NoError(t, ws.Close())

		want := map[string]Job[wireJob]{}
		for _, j := range append(wireCheckpointJobs(), wireLogJobs()...) {
			want[j.Id] = j
		}
		require.Equal(t, "wire", got.Name)
		require.Equal(t, wireOC, got.Overall)
		require.Len(t, got.Jobs, len(want), logName)
		for id, w := range want {
			g := got.Jobs[id]
			require.NotNil(t, g.LastUpdate)
			g.LastUpdate, w.LastUpdate = nil, nil // replay stamps the time it ran
			require.Equal(t, w, g, "%s: job %s", logName, id)
		}
	}
}

func TestWireFormat_WritesReleasedFormat(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ws, r, err := NewJsonSerializer[wireOverall, wireJob](filepath.Join(dir, "run.json"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })
	r.Name = "wire"
	r.Overall = wireOC
	for _, j := range wireCheckpointJobs() {
		r.Jobs[j.Id] = j
	}
	require.NoError(t, ws.CheckpointSync())
	want, err := os.ReadFile(filepath.Join(wireDir, "run.json"))
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(dir, "run.json"))
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(got))

	wantLines := nonEmptyLines(t, filepath.Join(wireDir, "run.incremental.jsonl"))
	require.Len(t, wantLines, len(wireLogJobs()))
	for i, j := range wireLogJobs() {
		// A checkpoint may move the log aside at any time, so repeat until the line is there to look at.
		lines := untilLogged(t, func() string {
			require.NoError(t, ws.JobUpdate(j))
			require.NoError(t, ws.JobUpdate(j))
			return filepath.Join(dir, "run.incremental.jsonl")
		})
		require.JSONEq(t, string(wantLines[i]), string(lines[len(lines)-1]))
	}
}

func untilLogged(t *testing.T, write func() string) [][]byte {
	t.Helper()
	for attempt := 0; attempt < 20; attempt++ {
		if lines := nonEmptyLines(t, write()); len(lines) > 0 {
			return lines
		}
	}
	require.Fail(t, "nothing was written to the log")
	return nil
}

// Runs real jobs with kicks, so anything the processor adds to the log is covered too.
func TestWireFormat_ProcessorLogHasOnlyKnownFields(t *testing.T) {
	t.Parallel()

	states := []State[struct{}, wireOverall, wireJob]{
		{
			TriggerState: TRIGGER_STATE_NEW,
			Concurrency:  1,
			Exec: func(ctx context.Context, ac struct{}, oc wireOverall, jc wireJob) (wireJob, string, []KickRequest[wireJob], error) {
				return jc, "done", []KickRequest[wireJob]{{C: jc, State: "done"}, {C: jc, State: "done"}}, nil
			},
		},
		{TriggerState: "done", Terminal: true},
	}
	lines := untilLogged(t, func() string {
		dir := t.TempDir()
		ws, r, err := NewJsonSerializer[wireOverall, wireJob](filepath.Join(dir, "run.json"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = ws.Close() })
		for i := 0; i < 10; i++ {
			r.AddJob(wireJob{Count: i})
		}
		p, err := NewProcessor(struct{}{}, states, ws, nil)
		require.NoError(t, err)
		require.NoError(t, p.Exec(context.Background(), r))
		return filepath.Join(dir, "run.incremental.jsonl")
	})
	for _, line := range lines {
		var rec, job map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(line, &rec))
		require.NoError(t, json.Unmarshal(rec["job"], &job))
		require.ElementsMatch(t, []string{"v", "op", "job"}, keys(rec), string(line))
		require.ElementsMatch(t, []string{"Id", "C", "State", "StateErrors", "LastUpdate"}, keys(job), string(line))
	}
}

func keys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
