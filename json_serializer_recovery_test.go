package jorb

import (
	"bufio"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Tests for starting from the files that a crashed process left behind.

const (
	stateFile  = "state.json"
	tmpFile    = "state.json.tmp"
	currentLog = "state.incremental.jsonl"
	oldLog     = "state.incremental.sealed.000001.jsonl"
	oldLog2    = "state.incremental.sealed.000002.jsonl" // only v0.0.18 wrote more than one old log
	oldLog10   = "state.incremental.sealed.000010.jsonl"
)

// files is a folder's content, by file name.
type files map[string]string

func writeFiles(t *testing.T, dir string, fs files) {
	t.Helper()
	for name, data := range fs {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0600))
	}
}

func readFiles(t *testing.T, dir string) files {
	t.Helper()
	fs := files{}
	for _, name := range dirNames(t, dir) {
		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		fs[name] = string(data)
	}
	return fs
}

// jobJSON is a job whose LastUpdate also depends on count, so that a test can tell if it was changed.
func jobJSON(id string, count int) string {
	return fmt.Sprintf(`{"Id":%q,"C":{"Count":%d},"State":"s","StateErrors":{},"LastUpdate":"2024-01-01T00:00:%02dZ"}`, id, count, count)
}

func stateJSON(jobs ...string) string {
	var fields []string
	for _, job := range jobs {
		var j struct{ Id string }
		if err := json.Unmarshal([]byte(job), &j); err != nil {
			panic(err)
		}
		fields = append(fields, fmt.Sprintf("%q:%s", j.Id, job))
	}
	return `{"Name":"n","Jobs":{` + strings.Join(fields, ",") + `},"Overall":{}}`
}

func logJSON(jobs ...string) string {
	var lines string
	for _, job := range jobs {
		lines += `{"v":1,"op":"job","job":` + job + "}\n"
	}
	return lines
}

// requireCounts checks that the run has exactly the jobs in want, each with its count and with the LastUpdate that
// jobJSON gave it.
func requireCounts[OC any](t *testing.T, want map[string]int, run *Run[OC, MyJobContext]) {
	t.Helper()
	got := map[string]int{}
	for id, job := range run.Jobs {
		got[id] = job.C.Count
		require.NotNil(t, job.LastUpdate)
		require.Equal(t, job.C.Count, job.LastUpdate.Second(), "LastUpdate of %s", id)
	}
	require.Equal(t, want, got)
}

func TestRecovery_OpensLeftoverFiles(t *testing.T) {
	t.Parallel()
	a := func(count int) string { return jobJSON("a", count) }
	kick := func(count int) string { return jobJSON("a->0", count) }
	state := stateJSON(a(9), jobJSON("idle", 1))
	// Later updates have lower counts, so that a test fails if the highest count wins instead of the latest update.
	is := func(count int) map[string]int { return map[string]int{"a": count, "idle": 1} }
	empty := map[string]int{}

	cases := []struct {
		name    string
		files   files
		want    map[string]int
		wantErr string // if set, opening must fail and name this file and line
	}{
		{"nothing", files{}, empty, ""},
		{"state file only", files{stateFile: state}, is(9), ""},
		{"current log", files{stateFile: state, currentLog: logJSON(a(8), a(7))}, is(7), ""},
		{"old log", files{stateFile: state, oldLog: logJSON(a(8), a(7))}, is(7), ""},
		{"old and current log", files{stateFile: state, oldLog: logJSON(a(8)), currentLog: logJSON(a(7))}, is(7), ""},
		{"several old logs from v0.0.18", files{stateFile: state, oldLog: logJSON(a(8)), oldLog2: logJSON(a(7)), oldLog10: logJSON(a(6))}, is(6), ""},
		{"several old logs and a current log", files{stateFile: state, oldLog2: logJSON(a(8)), oldLog10: logJSON(a(7)), currentLog: logJSON(a(6))}, is(6), ""},
		{"empty logs", files{stateFile: state, oldLog: "", currentLog: ""}, is(9), ""},
		{"empty lines", files{stateFile: state, currentLog: "\n" + logJSON(a(8)) + "\n"}, is(8), ""},
		{"only the newline is missing", files{stateFile: state, currentLog: strings.TrimSuffix(logJSON(a(8)), "\n")}, is(8), ""},
		{"new job in a log", files{stateFile: state, currentLog: logJSON(jobJSON("b", 1))}, map[string]int{"a": 9, "idle": 1, "b": 1}, ""},
		{"kick and parent in the old log", files{stateFile: state, oldLog: logJSON(kick(1), a(8))}, map[string]int{"a": 8, "idle": 1, "a->0": 1}, ""},
		{"kick and parent in the current log", files{stateFile: state, currentLog: logJSON(kick(1), a(8))}, map[string]int{"a": 8, "idle": 1, "a->0": 1}, ""},
		{"kick goes on in the current log", files{stateFile: state, oldLog: logJSON(kick(2), a(8)), currentLog: logJSON(kick(1))}, map[string]int{"a": 8, "idle": 1, "a->0": 1}, ""},

		{"unfinished full write", files{stateFile: state, tmpFile: `{"Na`, oldLog: logJSON(a(8))}, is(8), ""},
		{"long unfinished full write, no logs", files{stateFile: state, tmpFile: strings.Repeat("x", 10_000)}, is(9), ""},
		{"complete .tmp file is not read", files{stateFile: state, tmpFile: stateJSON(a(1))}, is(9), ""},

		{"no state file, unfinished full write", files{tmpFile: `{"Na`, oldLog: logJSON(a(8))}, empty, ""},
		{"no state file, complete .tmp file", files{tmpFile: state}, empty, ""},
		{"no state file, old and current log", files{oldLog: logJSON(a(8)), currentLog: logJSON(a(7))}, empty, ""},
		{"no state file, bad log", files{currentLog: "{bad\n"}, empty, ""},

		{"cut-off last line in the current log", files{stateFile: state, currentLog: logJSON(a(8)) + `{"v":1,"op":"jo`}, nil, currentLog + ": line 2"},
		{"cut-off last line in the old log", files{stateFile: state, oldLog: logJSON(a(8)) + `{"v":1,"op":"jo`, currentLog: logJSON(a(7))}, nil, oldLog + ": line 2"},
		{"bad first line", files{stateFile: state, currentLog: "{bad\n" + logJSON(a(8))}, nil, currentLog + ": line 1"},
		{"bad middle line in the current log", files{stateFile: state, oldLog: logJSON(a(8)), currentLog: logJSON(a(7)) + "{bad\n" + logJSON(a(6))}, nil, currentLog + ": line 2"},
		{"bad middle line in the old log", files{stateFile: state, oldLog: logJSON(a(8)) + "{bad\n" + logJSON(a(7)), currentLog: logJSON(a(6))}, nil, oldLog + ": line 2"},
		{"unknown version", files{stateFile: state, currentLog: `{"v":2,"op":"job","job":` + a(8) + "}\n"}, nil, currentLog + ": line 1: unsupported log line version 2"},
		{"missing version", files{stateFile: state, currentLog: `{"op":"job","job":` + a(8) + "}\n"}, nil, currentLog + ": line 1: unsupported log line version 0"},
		{"unknown op", files{stateFile: state, currentLog: `{"v":1,"op":"delete","job":` + a(8) + "}\n"}, nil, currentLog + `: line 1: unknown op "delete"`},
		{"missing op", files{stateFile: state, currentLog: `{"v":1,"job":` + a(8) + "}\n"}, nil, currentLog + `: line 1: unknown op ""`},
		{"empty state file", files{stateFile: "", currentLog: logJSON(a(8))}, nil, stateFile},
		{"cut-off state file", files{stateFile: state[:len(state)/2], tmpFile: state, currentLog: logJSON(a(8))}, nil, stateFile},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, stateFile)
			writeFiles(t, dir, tc.files)
			ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](path)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Equal(t, tc.files, readFiles(t, dir), "a failed start must not change any file")
				return
			}
			require.NoError(t, err)
			requireCounts(t, tc.want, run)
			require.Empty(t, logFiles(t, dir))

			// What the logs added must be in the state file now that they are gone.
			_, run2, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(copyDir(t, dir), stateFile))
			require.NoError(t, err)
			requireCounts(t, tc.want, run2)

			// Saving must work whatever was left behind. Check after one full write, because a second would hide
			// leftover data that the first one failed to replace.
			run.UpdateJob(walJob("new", 1))
			require.NoError(t, ws.JobUpdate(run.Jobs["new"]))
			waitForFullWrite(ws)
			require.Equal(t, len(tc.want)+1, checkpointJobs(t, path))
			require.NoError(t, ws.JobUpdate(run.Jobs["new"]))
			require.NoError(t, ws.Close())
			require.Equal(t, len(tc.want)+1, checkpointJobs(t, path))
			require.NoFileExists(t, path+".tmp")
			require.Empty(t, oldLogs(t, dir))
		})
	}
}

// crashesDuringRecovery returns what is on disk if a start from fs is killed after each of its steps. recovered is
// the state file it writes.
func crashesDuringRecovery(fs files, recovered string) []files {
	var logs []string // in the order they are deleted
	for _, name := range []string{oldLog, oldLog2, oldLog10, currentLog} {
		if _, ok := fs[name]; ok {
			logs = append(logs, name)
		}
	}
	var crashes []files
	now := maps.Clone(fs)
	crash := func() { crashes = append(crashes, maps.Clone(now)) }

	if _, ok := fs[stateFile]; ok && len(logs) > 0 {
		for _, written := range []int{0, len(recovered) / 2, len(recovered)} {
			now[tmpFile] = recovered[:written]
			crash()
		}
		delete(now, tmpFile)
		now[stateFile] = recovered
		crash()
	}
	for _, name := range logs {
		delete(now, name)
		crash()
	}
	return crashes
}

// However often a start is killed, and after whichever step, the next one must get the same run. This tries every
// set of files that such kills can leave, until there are no new ones.
//
// TestRecovery_FailsThenWorks checks that the steps really happen in this order.
func TestRecovery_SameRunAfterAnyCrashes(t *testing.T) {
	t.Parallel()
	a := func(count int) string { return jobJSON("a", count) }
	b := func(count int) string { return jobJSON("b", count) }
	state := stateJSON(a(9), b(9), jobJSON("idle", 1))
	for _, tc := range []struct {
		name  string
		files files
		want  map[string]int
	}{
		{"no logs", files{stateFile: state}, map[string]int{"a": 9, "b": 9, "idle": 1}},
		{"old log", files{stateFile: state, oldLog: logJSON(a(8), b(8), a(7))}, map[string]int{"a": 7, "b": 8, "idle": 1}},
		{"current log", files{stateFile: state, currentLog: logJSON(a(8), b(8), a(7))}, map[string]int{"a": 7, "b": 8, "idle": 1}},
		{"old and current log", files{stateFile: state, oldLog: logJSON(a(8), b(8)), currentLog: logJSON(a(7), jobJSON("a->0", 1), a(6))},
			map[string]int{"a": 6, "b": 8, "idle": 1, "a->0": 1}},
		{"logs from v0.0.18", files{stateFile: state, oldLog: logJSON(a(8), b(8)), oldLog2: logJSON(a(7)), oldLog10: logJSON(b(7)), currentLog: logJSON(a(6))},
			map[string]int{"a": 6, "b": 7, "idle": 1}},
		{"no state file", files{oldLog: logJSON(a(8)), currentLog: logJSON(a(7))}, map[string]int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// start opens the files and returns the state file afterwards.
			start := func(fs files) string {
				dir := t.TempDir()
				writeFiles(t, dir, fs)
				path, link := filepath.Join(dir, stateFile), filepath.Join(dir, "link")
				if _, ok := fs[stateFile]; ok {
					require.NoError(t, os.Link(path, link))
				}
				_, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](path)
				require.NoError(t, err, "%v", fs)
				// The link still leads to the old state file. It must be replaced as a whole, because a crash while
				// writing over it would leave half a file.
				require.Equal(t, fs[stateFile], readFiles(t, dir)["link"])
				requireCounts(t, tc.want, run)
				require.Empty(t, logFiles(t, dir))
				return readFiles(t, dir)[stateFile]
			}
			recovered := start(tc.files)
			seen := map[string]bool{}
			for todo := []files{tc.files}; len(todo) > 0; todo = todo[1:] {
				for _, crashed := range crashesDuringRecovery(todo[0], recovered) {
					if key := fmt.Sprint(crashed); !seen[key] {
						seen[key] = true
						require.Equal(t, recovered, start(crashed), "%v", crashed)
						todo = append(todo, crashed)
					}
				}
			}
			t.Logf("%d different sets of files after a crash", len(seen))
		})
	}
}

// breakingOC puts a folder in the place of the file Break when it is encoded. In a start that is after everything
// has been read and before anything is replaced or deleted, so whatever the start does with that file next fails.
type breakingOC struct{ Break string }

func (b breakingOC) MarshalJSON() ([]byte, error) {
	if moved := b.Break + ".moved"; b.Break != "" {
		if _, err := os.Stat(moved); os.IsNotExist(err) { // only the first time
			if err := os.Rename(b.Break, moved); err != nil {
				return nil, err
			}
			if err := os.MkdirAll(filepath.Join(b.Break, "in the way"), 0700); err != nil {
				return nil, err
			}
		}
	}
	return json.Marshal(map[string]string{"Break": b.Break})
}

// A start that can't finish must return an error that names the file, and work once the cause is gone.
func TestRecovery_FailsThenWorks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		broken    string
		noState   bool
		wantFiles []string // what must be left besides the broken file, if it is not the state file as it was
		replaced  bool     // whether the state file must have been replaced already
	}{
		{name: "can't write the .tmp file", broken: tmpFile, wantFiles: []string{oldLog, currentLog}},
		{name: "can't replace the state file", broken: stateFile, wantFiles: []string{oldLog, currentLog, tmpFile}},
		{name: "can't delete the old log", broken: oldLog, wantFiles: []string{currentLog}, replaced: true},
		{name: "can't delete the current log", broken: currentLog, wantFiles: nil, replaced: true},
		{name: "can't delete the old log, no state file", broken: oldLog, noState: true, wantFiles: []string{currentLog}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path, broken := filepath.Join(dir, stateFile), filepath.Join(dir, tc.broken)
			fs := files{oldLog: logJSON(jobJSON("a", 8)), currentLog: logJSON(jobJSON("a", 7))}
			want := map[string]int{}
			if !tc.noState {
				overall, err := json.Marshal(map[string]string{"Break": broken})
				require.NoError(t, err)
				fs[stateFile] = strings.Replace(stateJSON(jobJSON("a", 9), jobJSON("idle", 1)), `"Overall":{}`, `"Overall":`+string(overall), 1)
				want = map[string]int{"a": 7, "idle": 1}
			}
			writeFiles(t, dir, fs)
			if tc.noState || tc.broken == tmpFile { // these are not read, so they can be broken from the start
				require.NoError(t, os.RemoveAll(broken))
				require.NoError(t, os.MkdirAll(filepath.Join(broken, "in the way"), 0700))
				require.NoError(t, os.WriteFile(broken+".moved", []byte(fs[tc.broken]), 0600))
			}

			_, _, err := NewJsonSerializer[breakingOC, MyJobContext](path)
			require.ErrorContains(t, err, broken)

			require.NoError(t, os.RemoveAll(broken))
			left := readFiles(t, dir)
			delete(left, tc.broken+".moved")
			if !tc.noState && tc.broken != stateFile {
				require.Equal(t, tc.replaced, left[stateFile] != fs[stateFile])
				delete(left, stateFile)
			}
			var names []string
			for name := range left {
				names = append(names, name)
			}
			require.ElementsMatch(t, tc.wantFiles, names)

			if tc.broken != tmpFile {
				writeFiles(t, dir, files{tc.broken: fs[tc.broken]})
			}
			_, run, err := NewJsonSerializer[breakingOC, MyJobContext](path)
			require.NoError(t, err)
			requireCounts(t, want, run)
			require.Empty(t, logFiles(t, dir))
		})
	}
}

// After a recovery everything must go on as usual, including the next crash and the next recovery.
func TestRecovery_ContinuesAfterRecovery(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	want := map[string]int{}
	for round := 0; round < 5; round++ {
		ws, run, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(dir, stateFile))
		require.NoError(t, err)
		got := map[string]int{}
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

		// Stop in the middle of a full write, with updates in the old log and in the current one.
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

const recoveryChildEnv = "JORB_RECOVERY_CHILD"

// Kills a process again and again while it is starting from a large run. The next start must always get the same run.
//
// The old log is split into hundreds of numbered ones, as v0.0.18 could leave. Deleting one file is too quick for a
// kill to land there.
func TestRecovery_SurvivesKillDuringStart(t *testing.T) {
	if path := os.Getenv(recoveryChildEnv); path != "" {
		fmt.Println("starting")
		_, _, err := NewJsonSerializer[MyOverallContext, scaleJC](path)
		require.NoError(t, err)
		fmt.Println("started")
		return
	}
	jobs, kills := 2000, 25
	if testing.Short() {
		kills = 10
	}

	// Every job is in the state file, half of them are also in an old log and a quarter in the current log.
	run := NewRun[MyOverallContext, scaleJC]("large", MyOverallContext{})
	seedScaleJobs(run, jobs)
	encode := func(v any) string {
		data, err := json.Marshal(v)
		require.NoError(t, err)
		return string(data)
	}
	crashed := files{stateFile: encode(run)}
	var current strings.Builder
	for i := 0; i < jobs/2; i++ {
		job := run.Jobs[fmt.Sprint(i)]
		job.C.Steps = 1
		crashed[fmt.Sprintf("state.incremental.sealed.%06d.jsonl", 1+i/2)] += logJSON(encode(job))
		if i%2 == 0 {
			job.C.Steps = 2
			current.WriteString(logJSON(encode(job)))
		}
	}
	crashed[currentLog] = current.String()

	// start runs the child on dir, and kills it when killAfter has passed since it began to start. It reports whether
	// the child finished starting, and how long that took.
	start := func(dir string, killAfter time.Duration) (finished bool, took time.Duration) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRecovery_SurvivesKillDuringStart$")
		cmd.Env = append(os.Environ(), recoveryChildEnv+"="+filepath.Join(dir, stateFile))
		out, err := cmd.StdoutPipe()
		require.NoError(t, err)
		require.NoError(t, cmd.Start())
		var began time.Time
		for sc := bufio.NewScanner(out); sc.Scan(); {
			switch sc.Text() {
			case "starting":
				began = time.Now()
				if killAfter > 0 {
					defer time.AfterFunc(killAfter, func() { _ = cmd.Process.Kill() }).Stop()
				}
			case "started":
				finished, took = true, time.Since(began)
			}
		}
		if err := cmd.Wait(); killAfter == 0 {
			require.NoError(t, err)
		}
		return finished, took
	}

	dir := t.TempDir()
	writeFiles(t, dir, crashed)
	finished, took := start(dir, 0)
	require.True(t, finished)
	recovered := readFiles(t, dir)
	require.Equal(t, []string{stateFile}, dirNames(t, dir))
	_, got, err := NewJsonSerializer[MyOverallContext, scaleJC](filepath.Join(dir, stateFile))
	require.NoError(t, err)
	require.Len(t, got.Jobs, jobs)
	for i := 0; i < jobs; i++ {
		want := 0
		if i < jobs/2 {
			want = 2 - i%2
		}
		require.Equal(t, want, got.Jobs[fmt.Sprint(i)].C.Steps, "job %d", i)
	}

	rng := rand.New(rand.NewSource(1))
	inside, writing, deleting := 0, 0, 0
	for k := 0; k < kills; k++ {
		if len(logFiles(t, dir)) == 0 { // the last start got to the end, so crash again
			writeFiles(t, dir, crashed)
		}
		before := readFiles(t, dir)
		if finished, _ := start(dir, 1+time.Duration(rng.Int63n(int64(took)))); finished {
			continue
		}
		inside++
		now := readFiles(t, dir)
		if now[tmpFile] != before[tmpFile] && now[stateFile] == before[stateFile] {
			writing++
		} else if len(now) < len(before) && len(logFiles(t, dir)) > 0 {
			deleting++
		}

		// Look at a copy, so the next child has to go on from here.
		copied := copyDir(t, dir)
		_, _, err := NewJsonSerializer[MyOverallContext, scaleJC](filepath.Join(copied, stateFile))
		require.NoError(t, err, "kill %d", k)
		require.True(t, recovered[stateFile] == readFiles(t, copied)[stateFile], "kill %d: the next start got a different run", k)
	}
	require.NotZero(t, inside, "no kill landed during a start, so the test proved nothing")
	t.Logf("%d kills, %d during a start: %d while writing the .tmp file, %d while deleting logs; a start takes %v",
		kills, inside, writing, deleting, took.Round(time.Millisecond))
}
