package jorb

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	stateFile  = "state.json"
	tmpFile    = "state.json.tmp"
	currentLog = "state.incremental.jsonl"
	oldLog     = "state.incremental.sealed.000001.jsonl"
	oldLog2    = "state.incremental.sealed.000002.jsonl" // only v0.0.18 wrote more than one old log
	oldLog10   = "state.incremental.sealed.000010.jsonl"

	folder = "a folder with something in it" // as the content of a file: put a folder in its place
)

type (
	files  map[string]string // the content of each file, by name
	counts map[string]int    // the Count of each job, by ID
)

// job is the JSON of a job. Its LastUpdate also depends on count, to notice if that changes. A job with count 0 has no
// LastUpdate, like the kicked jobs that v0.0.18 logged.
func job(id string, count int) string {
	if count == 0 {
		return fmt.Sprintf(`{"Id":%q,"C":{"Count":0},"State":"s","StateErrors":{},"LastUpdate":null}`, id)
	}
	return fmt.Sprintf(`{"Id":%q,"C":{"Count":%d},"State":"s","StateErrors":{},"LastUpdate":"2024-01-01T00:00:%02dZ"}`, id, count, count)
}

// state is a state.json with job "a" at the given count, a job "idle" that is in no log, and any others.
func state(a int, others ...string) string {
	jobs := `"a":` + job("a", a) + `,"idle":` + job("idle", 1)
	for i, other := range others {
		jobs += fmt.Sprintf(`,"a->%d":%s`, i, other)
	}
	return `{"Name":"n","Jobs":{` + jobs + `},"Overall":{}}`
}

// lines is a log with one line for each job.
func lines(jobs ...string) string {
	var log string
	for _, j := range jobs {
		log += `{"v":1,"op":"job","job":` + j + "}\n"
	}
	return log
}

// Each case puts files on disk that a killed program could have left, and opens the run. The program can also be killed
// while it starts, so what that leaves is here too.
//
// The count of "a" goes down with each change, so a case fails if the highest count wins and not the last change.
func TestNewJsonSerializer_StartsFromLeftoverFiles(t *testing.T) {
	t.Parallel()
	a9, a8, a7, a6 := job("a", 9), job("a", 8), job("a", 7), job("a", 6)
	kick2, kick1 := job("a->0", 2), job("a->0", 1)
	only := []string{stateFile}

	for _, tc := range []struct {
		name    string
		before  files
		jobs    counts   // the jobs in the run
		after   []string // the files that are left
		wantErr string   // if set, opening fails with this
	}{
		// The program was killed while jobs were running.
		{"nothing", files{}, counts{}, nil, ""},
		{"no logs", files{stateFile: state(9)}, counts{"a": 9, "idle": 1}, only, ""},
		{"current log", files{stateFile: state(9), currentLog: lines(a8, a7)}, counts{"a": 7, "idle": 1}, only, ""},
		{"old log", files{stateFile: state(9), oldLog: lines(a8, a7)}, counts{"a": 7, "idle": 1}, only, ""},
		{"both logs", files{stateFile: state(9), oldLog: lines(a8), currentLog: lines(a7)}, counts{"a": 7, "idle": 1}, only, ""},
		{"both logs, unfinished full write", files{stateFile: state(9), tmpFile: `{"Na`, oldLog: lines(a8), currentLog: lines(a7)}, counts{"a": 7, "idle": 1}, only, ""},
		{"both logs, full write done but not renamed", files{stateFile: state(9), tmpFile: state(8), oldLog: lines(a8), currentLog: lines(a7)}, counts{"a": 7, "idle": 1}, only, ""},
		{"both logs, full write renamed", files{stateFile: state(8), oldLog: lines(a8), currentLog: lines(a7)}, counts{"a": 7, "idle": 1}, only, ""},
		{"empty logs", files{stateFile: state(9), oldLog: "", currentLog: ""}, counts{"a": 9, "idle": 1}, only, ""},
		{"kick and parent in the old log", files{stateFile: state(9), oldLog: lines(kick1, a8)}, counts{"a": 8, "a->0": 1, "idle": 1}, only, ""},
		{"kick and parent in the current log", files{stateFile: state(9), currentLog: lines(kick1, a8)}, counts{"a": 8, "a->0": 1, "idle": 1}, only, ""},
		{"kick goes on in the current log", files{stateFile: state(9), oldLog: lines(kick2, a8), currentLog: lines(kick1)}, counts{"a": 8, "a->0": 1, "idle": 1}, only, ""},

		// The program was killed while it started. Before that, the files were as in "both logs" above.
		{"killed before writing the .tmp file", files{stateFile: state(9), tmpFile: "", oldLog: lines(a8), currentLog: lines(a7)}, counts{"a": 7, "idle": 1}, only, ""},
		{"killed halfway through the .tmp file", files{stateFile: state(9), tmpFile: state(7)[:100], oldLog: lines(a8), currentLog: lines(a7)}, counts{"a": 7, "idle": 1}, only, ""},
		{"killed before the rename", files{stateFile: state(9), tmpFile: state(7), oldLog: lines(a8), currentLog: lines(a7)}, counts{"a": 7, "idle": 1}, only, ""},
		{"killed after the rename", files{stateFile: state(7), oldLog: lines(a8), currentLog: lines(a7)}, counts{"a": 7, "idle": 1}, only, ""},
		{"killed after deleting the old log", files{stateFile: state(7), currentLog: lines(a7)}, counts{"a": 7, "idle": 1}, only, ""},
		{"killed after deleting the current log", files{stateFile: state(7)}, counts{"a": 7, "idle": 1}, only, ""},
		{"only had an old log, killed after the rename", files{stateFile: state(7), oldLog: lines(a8, a7)}, counts{"a": 7, "idle": 1}, only, ""},
		{"kicks, killed after the rename", files{stateFile: state(8, kick1), oldLog: lines(kick2, a8), currentLog: lines(kick1)}, counts{"a": 8, "a->0": 1, "idle": 1}, only, ""},

		// A .tmp file may be cut off, so it must not be read, even if it looks complete.
		{"no logs, complete .tmp file", files{stateFile: state(9), tmpFile: state(1)}, counts{"a": 9, "idle": 1}, []string{stateFile, tmpFile}, ""},
		{".tmp file longer than the new one", files{stateFile: state(9), tmpFile: strings.Repeat("x", 10_000), currentLog: lines(a8)}, counts{"a": 8, "idle": 1}, only, ""},

		// Without state.json, the logs are missing the jobs that were still waiting, so the run must start again.
		{"no state.json, both logs", files{oldLog: lines(a8), currentLog: lines(a7)}, counts{}, nil, ""},
		{"no state.json, killed after deleting the old log", files{currentLog: lines(a7)}, counts{}, nil, ""},
		{"no state.json, unfinished full write", files{tmpFile: `{"Na`, oldLog: lines(a8)}, counts{}, []string{tmpFile}, ""},
		{"no state.json, complete .tmp file", files{tmpFile: state(9)}, counts{}, []string{tmpFile}, ""},

		// v0.0.18 could leave several old logs.
		{"several old logs", files{stateFile: state(9), oldLog: lines(a8), oldLog2: lines(a7), oldLog10: lines(a6)}, counts{"a": 6, "idle": 1}, only, ""},
		{"several old logs and a current log", files{stateFile: state(9), oldLog2: lines(a8), oldLog10: lines(a7), currentLog: lines(a6)}, counts{"a": 6, "idle": 1}, only, ""},
		{"several old logs, killed after deleting one", files{stateFile: state(6), oldLog10: lines(a7), currentLog: lines(a6)}, counts{"a": 6, "idle": 1}, only, ""},
		{"kick without a time", files{stateFile: state(9), currentLog: lines(job("a->0", 0), a8)}, counts{"a": 8, "a->0": 0, "idle": 1}, only, ""},

		// Files that can't be read. Nothing may change, so that someone can repair them.
		{"cut-off last line in the current log", files{stateFile: state(9), currentLog: lines(a8) + `{"v":1,"op":"jo`}, nil, []string{currentLog, stateFile}, currentLog + ": line 2"},
		{"cut-off last line in the old log", files{stateFile: state(9), oldLog: lines(a8) + `{"v":1,"op":"jo`, currentLog: lines(a7)}, nil, []string{currentLog, oldLog, stateFile}, oldLog + ": line 2"},
		{"bad first line", files{stateFile: state(9), currentLog: "{bad\n" + lines(a8)}, nil, []string{currentLog, stateFile}, currentLog + ": line 1"},
		{"bad middle line in the current log", files{stateFile: state(9), oldLog: lines(a9), currentLog: lines(a8) + "{bad\n" + lines(a7)}, nil, []string{currentLog, oldLog, stateFile}, currentLog + ": line 2"},
		{"bad middle line in the old log", files{stateFile: state(9), oldLog: lines(a8) + "{bad\n" + lines(a7)}, nil, []string{oldLog, stateFile}, oldLog + ": line 2"},
		{"unknown version", files{stateFile: state(9), currentLog: `{"v":2,"op":"job","job":` + a8 + `}`}, nil, []string{currentLog, stateFile}, currentLog + ": line 1: unsupported log line version 2"},
		{"missing version", files{stateFile: state(9), currentLog: `{"op":"job","job":` + a8 + `}`}, nil, []string{currentLog, stateFile}, currentLog + ": line 1: unsupported log line version 0"},
		{"unknown op", files{stateFile: state(9), currentLog: `{"v":1,"op":"delete","job":` + a8 + `}`}, nil, []string{currentLog, stateFile}, currentLog + `: line 1: unknown op "delete"`},
		{"empty state.json", files{stateFile: "", currentLog: lines(a8)}, nil, []string{currentLog, stateFile}, stateFile},
		{"cut-off state.json", files{stateFile: state(9)[:100], currentLog: lines(a8)}, nil, []string{currentLog, stateFile}, stateFile},
		{"folder in place of state.json", files{stateFile: folder, oldLog: lines(a8), currentLog: lines(a7)}, nil, []string{currentLog, oldLog, stateFile}, stateFile},
		{"folder in place of the current log", files{stateFile: state(9), oldLog: lines(a8), currentLog: folder}, nil, []string{currentLog, oldLog, stateFile}, currentLog + ": read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			putFiles(t, dir, tc.before)
			run, err := openDir(dir)
			require.Equal(t, tc.after, dirNames(t, dir))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				requireUnchanged(t, dir, tc.before)
				return
			}
			require.NoError(t, err)
			requireJobs(t, tc.jobs, run)

			again, err := openDir(dir)
			require.NoError(t, err)
			// As JSON, because the same time can differ in memory after it was read from a file.
			want, err := json.Marshal(run.Jobs)
			require.NoError(t, err)
			got, err := json.Marshal(again.Jobs)
			require.NoError(t, err)
			require.Equal(t, string(want), string(got))
			require.Equal(t, tc.after, dirNames(t, dir))
		})
	}
}

// saveRunCalls returns the calls that saveRun makes, with one for each log, so that a test can stop between them.
func saveRunCalls[OC, JC any](w *JsonSerializer[OC, JC], snap *savedRun[OC], logs ...string) []func() error {
	calls := []func() error{
		func() error { return w.writeTmpFile(snap) },
		w.renameTmpFile,
	}
	for _, log := range logs {
		calls = append(calls, func() error { return deleteLogs(log) })
	}
	return calls
}

// A start changes files one after the other, and the program can be killed between any two of them. This stops a start
// after each of its changes, does the same to the next start, and then opens the run. It must always be the same.
func TestNewJsonSerializer_SameRunIfStartsAreKilled(t *testing.T) {
	t.Parallel()
	before := files{stateFile: state(9), oldLog: lines(job("a", 8)), currentLog: lines(job("a", 7))}
	stopAfter := []struct {
		change string
		left   []string // the files that are left
		saved  string   // the Count of "a" in state.json
	}{
		{"nothing", []string{currentLog, oldLog, stateFile}, `"Count":9`},
		{"writing the .tmp file", []string{currentLog, oldLog, stateFile, tmpFile}, `"Count":9`},
		{"renaming it", []string{currentLog, oldLog, stateFile}, `"Count":7`},
		{"deleting the old log", []string{currentLog, stateFile}, `"Count":7`},
		{"deleting the current log", []string{stateFile}, `"Count":7`},
	}
	// start does what openRun does, but stops after n changes. It returns how many there are.
	start := func(dir string, n int) int {
		w := newSerializerFor[MyOverallContext, MyJobContext](filepath.Join(dir, stateFile))
		logs, err := w.leftoverLogs()
		require.NoError(t, err)
		if len(logs) == 0 {
			return 0
		}
		w.run, _, err = w.readRun(logs)
		require.NoError(t, err)
		snap, err := w.snapshotRun()
		require.NoError(t, err)
		calls := saveRunCalls(w, snap, logs...)
		for _, call := range calls[:min(n, len(calls))] {
			require.NoError(t, call())
		}
		return len(calls)
	}

	// All calls together must do the same as the real start, or this test checks something else.
	stopped, real := t.TempDir(), t.TempDir()
	putFiles(t, stopped, before)
	putFiles(t, real, before)
	start(stopped, len(stopAfter)-1)
	_, err := openDir(real)
	require.NoError(t, err)
	requireSameFiles(t, real, stopped)

	for first, want := range stopAfter {
		for second := range stopAfter {
			dir := t.TempDir()
			putFiles(t, dir, before)
			require.Equal(t, len(stopAfter)-1, start(dir, first), "every change must be listed above")
			require.Equal(t, want.left, dirNames(t, dir), "after %s", want.change)
			data, err := os.ReadFile(filepath.Join(dir, stateFile))
			require.NoError(t, err)
			require.Contains(t, string(data), want.saved, "after %s", want.change)

			start(dir, second)
			run, err := openDir(dir)
			require.NoError(t, err)
			requireJobs(t, counts{"a": 7, "idle": 1}, run)
			require.Equal(t, []string{stateFile}, dirNames(t, dir))
		}
	}
}

// If a start can't write, rename or delete a file, it must return an error that names the file, and must not lose
// anything. Once the problem is fixed, the run must open with all its jobs.
func TestNewJsonSerializer_FailsThenStartsOnceFixed(t *testing.T) {
	t.Parallel()
	a8, a7 := job("a", 8), job("a", 7)
	for _, tc := range []struct {
		name     string
		before   files
		readOnly bool   // whether files in the folder can't be created, renamed or deleted
		failsOn  string // the file the error must name
		jobs     counts // the jobs in the run once the cause is gone
	}{
		{"folder in place of the .tmp file", files{stateFile: state(9), tmpFile: folder, oldLog: lines(a8), currentLog: lines(a7)}, false, tmpFile, counts{"a": 7, "idle": 1}},
		{"can't create the .tmp file", files{stateFile: state(9), oldLog: lines(a8), currentLog: lines(a7)}, true, tmpFile, counts{"a": 7, "idle": 1}},
		// The .tmp file is there already, so it can be written.
		{"can't rename the .tmp file", files{stateFile: state(9), tmpFile: "", oldLog: lines(a8), currentLog: lines(a7)}, true, "rename", counts{"a": 7, "idle": 1}},
		// There is no state.json here. With one, a read-only folder would already make the rename fail.
		{"can't delete the old log", files{oldLog: lines(a8), currentLog: lines(a7)}, true, oldLog, counts{}},
		{"can't delete the current log", files{currentLog: lines(a7)}, true, currentLog, counts{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.readOnly && os.Geteuid() == 0 {
				t.Skip("root can write to a read-only folder")
			}
			dir := t.TempDir()
			putFiles(t, dir, tc.before)
			if tc.readOnly {
				require.NoError(t, os.Chmod(dir, 0500))
				t.Cleanup(func() { _ = os.Chmod(dir, 0700) }) // so that it can be deleted
			}
			_, err := openDir(dir)
			require.ErrorContains(t, err, tc.failsOn)
			require.Len(t, dirNames(t, dir), len(tc.before))
			delete(tc.before, tmpFile)
			requireUnchanged(t, dir, tc.before)

			require.NoError(t, os.Chmod(dir, 0700))
			require.NoError(t, os.RemoveAll(filepath.Join(dir, tmpFile)))
			run, err := openDir(dir)
			require.NoError(t, err)
			requireJobs(t, tc.jobs, run)
			require.Empty(t, logFiles(t, dir))
		})
	}
}

type brokenOC struct{}

func (brokenOC) MarshalJSON() ([]byte, error) { return nil, errors.New("no JSON for this") }

// If Overall can't be turned into JSON, the new state.json would be incomplete. It must not replace the one that is there.
func TestNewJsonSerializer_FailsWhenOverallCannotBeEncoded(t *testing.T) {
	t.Parallel()
	before := files{stateFile: state(9), oldLog: lines(job("a", 8)), currentLog: lines(job("a", 7))}
	dir := t.TempDir()
	putFiles(t, dir, before)
	_, _, err := NewJsonSerializer[brokenOC, MyJobContext](filepath.Join(dir, stateFile))
	require.ErrorContains(t, err, "no JSON for this")
	requireUnchanged(t, dir, before)
	require.Equal(t, []string{currentLog, oldLog, stateFile}, dirNames(t, dir))
}

// If link is a symlink, link/../state.json is next to the folder that link points to, and not next to link. v0.0.18 saved
// state.json there, but wrote the logs next to link. If one of them were looked for in the other folder, changes would be
// lost.
func TestNewJsonSerializer_FindsFilesWhenPathGoesThroughSymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	besideLink, besideTarget := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	require.NoError(t, os.MkdirAll(filepath.Join(besideTarget, "target"), 0700))
	require.NoError(t, os.Mkdir(besideLink, 0700))
	require.NoError(t, os.Symlink(filepath.Join(besideTarget, "target"), filepath.Join(besideLink, "link")))
	path := besideLink + "/link/../" + stateFile
	putFiles(t, besideTarget, files{stateFile: state(9)})
	putFiles(t, besideLink, files{oldLog: lines(job("a", 8)), currentLog: lines(job("a", 7))})

	ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](path)
	require.NoError(t, err)
	requireJobs(t, counts{"a": 7, "idle": 1}, run)
	require.Empty(t, logFiles(t, besideLink))

	// Leave a change in the old log only, as if the program were killed in a full write.
	ws.fullWriteMu.Lock()
	run.UpdateJob(walJob("a", 6))
	require.NoError(t, ws.JobUpdate(run.Jobs["a"]))
	ws.logMu.Lock()
	_, err = ws.startFullWrite()
	ws.logMu.Unlock()
	require.NoError(t, err)
	_, run, err = NewJsonSerializer[MyOverallContext, MyJobContext](path)
	require.NoError(t, err)
	require.Equal(t, 6, run.Jobs["a"].C.Count)
}

func putFiles(t *testing.T, dir string, fs files) {
	t.Helper()
	for name, content := range fs {
		path := filepath.Join(dir, name)
		if content == folder {
			require.NoError(t, os.MkdirAll(filepath.Join(path, "something"), 0700))
			continue
		}
		require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	}
}

func openDir(dir string) (*Run[MyOverallContext, MyJobContext], error) {
	_, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(dir, stateFile))
	return run, err
}

func requireUnchanged(t *testing.T, dir string, want files) {
	t.Helper()
	for name, content := range want {
		if content == folder {
			require.DirExists(t, filepath.Join(dir, name, "something"))
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		require.Equal(t, content, string(data), name)
	}
}

// requireJobs checks that the run has exactly these jobs, and that each LastUpdate is still the one from the file, or the
// current time if it had none there.
func requireJobs(t *testing.T, want counts, run *Run[MyOverallContext, MyJobContext]) {
	t.Helper()
	got := counts{}
	for id, j := range run.Jobs {
		got[id] = j.C.Count
		require.NotNil(t, j.LastUpdate, id)
		if j.C.Count == 0 {
			require.WithinDuration(t, time.Now(), *j.LastUpdate, time.Minute, id)
			continue
		}
		require.Equal(t, j.C.Count, j.LastUpdate.Second(), "LastUpdate of %s", id)
	}
	require.Equal(t, want, got)
}

// A program can be killed again after it went on from a crash. This does that five times, each time in a full write.
func TestNewJsonSerializer_SurvivesRepeatedCrashes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	want := counts{}
	for round := 0; round < 5; round++ {
		ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(dir, stateFile))
		require.NoError(t, err)
		got := counts{}
		for id, job := range run.Jobs {
			got[id] = job.C.Count
		}
		require.Equal(t, want, got, "round %d", round)

		update := func(id string) {
			want[id]++
			run.UpdateJob(walJob(id, want[id]))
			require.NoError(t, ws.JobUpdate(run.Jobs[id]))
			waitForFullWrite(ws)
		}
		update("a") // also does a full write
		update(fmt.Sprint("new in round ", round))

		// Start a full write but don't finish it, so that there are changes in both logs.
		ws.fullWriteMu.Lock()
		logOnly := func(id string) {
			want[id]++
			run.UpdateJob(walJob(id, want[id]))
			require.NoError(t, ws.JobUpdate(run.Jobs[id]))
		}
		logOnly("a")
		logOnly("b")
		ws.logMu.Lock()
		_, err = ws.startFullWrite()
		ws.logMu.Unlock()
		require.NoError(t, err)
		logOnly("a")
		require.Equal(t, []string{currentLog, oldLog}, logFiles(t, dir))
		dir = copyDir(t, dir)
		ws.fullWriteMu.Unlock()
		require.NoError(t, ws.Close())
	}
}
