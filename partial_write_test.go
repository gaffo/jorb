//go:build unix

package jorb

import (
	"bytes"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

const partialWriteDirEnv = "JORB_PARTIAL_WRITE_DIR"

// A log write that fails partway must stop saving and leave the files alone. The next start must say which line is
// cut off, and deleting that line must bring back everything saved before it.
//
// The file size limit applies to the whole process, so the writes happen in a child process.
func TestJsonSerializer_FailedWriteStopsSaving(t *testing.T) {
	if dir := os.Getenv(partialWriteDirEnv); dir != "" {
		failOneWrite(t, dir)
		return
	}
	t.Parallel()

	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestJsonSerializer_FailedWriteStopsSaving$")
	cmd.Env = append(os.Environ(), partialWriteDirEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	log := filepath.Join(dir, "run.incremental.jsonl")
	_, _, err = NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(dir, "run.json"))
	require.ErrorContains(t, err, log)
	require.ErrorContains(t, err, "line 2")

	data, err := os.ReadFile(log)
	require.NoError(t, err)
	whole := data[:bytes.LastIndexByte(data, '\n')+1]
	require.Less(t, len(whole), len(data))
	require.NoError(t, os.WriteFile(log, whole, 0600))

	ws, r, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(dir, "run.json"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })
	require.Len(t, r.Jobs, 2)
	require.Contains(t, r.Jobs, "before")
	require.Contains(t, r.Jobs, "logged")
}

func failOneWrite(t *testing.T, dir string) {
	signal.Ignore(syscall.SIGXFSZ)
	ws, r, err := NewJsonSerializer[MyOverallContext, MyJobContext](filepath.Join(dir, "run.json"))
	require.NoError(t, err)
	r.UpdateJob(Job[MyJobContext]{Id: "before", State: STATE_DONE})
	require.NoError(t, ws.JobUpdate(r.Jobs["before"]))
	waitForFullWrite(ws)

	ws.ckMu.Lock() // no full write can start, so the next update stays in the log
	defer ws.ckMu.Unlock()
	require.NoError(t, ws.JobUpdate(Job[MyJobContext]{Id: "logged", State: STATE_DONE}))

	info, err := os.Stat(filepath.Join(dir, "run.incremental.jsonl"))
	require.NoError(t, err)
	require.NotZero(t, info.Size())
	var original syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_FSIZE, &original))
	limited := original
	limited.Cur = uint64(info.Size()) + 10
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limited))
	writeErr := ws.JobUpdate(Job[MyJobContext]{Id: "failed", State: STATE_DONE})
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &original))
	require.Error(t, writeErr)
	log, err := os.ReadFile(filepath.Join(dir, "run.incremental.jsonl"))
	require.NoError(t, err)
	require.Len(t, log, int(info.Size())+10)

	// Saving stays stopped, even though writing would work again.
	require.Equal(t, writeErr, ws.JobUpdate(Job[MyJobContext]{Id: "after", State: STATE_DONE}))
	logAfter, err := os.ReadFile(filepath.Join(dir, "run.incremental.jsonl"))
	require.NoError(t, err)
	require.Equal(t, log, logAfter)
}
