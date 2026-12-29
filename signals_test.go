package jorb

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestSignalChild is the program that the tests below start and send signals to. It runs one job that never
// finishes by itself. With SIGNAL_CHILD=stuck the job also ignores that it was canceled.
func TestSignalChild(t *testing.T) {
	mode := os.Getenv("SIGNAL_CHILD")
	if mode == "" {
		t.Skip("only runs when started by another test")
	}
	ctx, stop := ContextWithSignals(context.Background())
	defer stop()

	states := []State[struct{}, struct{}, struct{}]{{
		TriggerState: TRIGGER_STATE_NEW,
		Concurrency:  1,
		Exec: func(ctx context.Context, _ struct{}, _ struct{}, jc struct{}) (struct{}, string, []KickRequest[struct{}], error) {
			fmt.Println("running")
			<-ctx.Done()
			fmt.Println("canceled")
			if mode == "stuck" {
				time.Sleep(time.Minute)
			}
			return jc, TRIGGER_STATE_NEW, nil, ctx.Err()
		},
	}}
	serializer, run, err := NewJsonSerializer[struct{}, struct{}](os.Getenv("SIGNAL_CHILD_FILE"))
	require.NoError(t, err)
	run.AddJob(struct{}{})
	p, err := NewProcessor(struct{}{}, states, serializer, nil)
	require.NoError(t, err)

	require.ErrorIs(t, p.Exec(ctx, run), context.Canceled)
	require.NoError(t, serializer.Close())
	fmt.Println("closed")
}

// startSignalChild starts TestSignalChild and returns it along with a function that waits until it prints the
// given line. That function reports false if the program ends without printing it.
func startSignalChild(t *testing.T, mode, stateFile string) (*exec.Cmd, func(line string) bool) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSignalChild$")
	cmd.Env = append(os.Environ(), "SIGNAL_CHILD="+mode, "SIGNAL_CHILD_FILE="+stateFile)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	lines := bufio.NewScanner(out)
	return cmd, func(want string) bool {
		for lines.Scan() {
			if lines.Text() == want {
				return true
			}
		}
		return false
	}
}

func TestContextWithSignals_FirstSignalStopsCleanly(t *testing.T) {
	t.Parallel()
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			stateFile := filepath.Join(t.TempDir(), "run.json")
			child, waitFor := startSignalChild(t, "clean", stateFile)
			require.True(t, waitFor("running"))
			require.NoError(t, child.Process.Signal(sig))
			require.True(t, waitFor("closed"), "Exec should return so that the program can close the serializer")
			require.NoError(t, child.Wait())

			_, run, err := NewJsonSerializer[struct{}, struct{}](stateFile)
			require.NoError(t, err)
			require.Len(t, run.Jobs, 1)
		})
	}
}

func TestContextWithSignals_SecondSignalEndsTheProgram(t *testing.T) {
	t.Parallel()
	child, waitFor := startSignalChild(t, "stuck", filepath.Join(t.TempDir(), "run.json"))
	require.True(t, waitFor("running"))
	require.NoError(t, child.Process.Signal(syscall.SIGINT))
	require.True(t, waitFor("canceled"))

	// Signals get their normal effect back just after the context is canceled, so keep sending until it ends.
	ended := make(chan error, 1)
	go func() { ended <- child.Wait() }()
	deadline := time.After(20 * time.Second)
	for {
		_ = child.Process.Signal(syscall.SIGINT)
		select {
		case <-ended:
			status := child.ProcessState.Sys().(syscall.WaitStatus)
			require.True(t, status.Signaled(), "the signal should end the program, got %v", child.ProcessState)
			require.Equal(t, syscall.SIGINT, status.Signal())
			return
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			t.Fatal("the program ignored the second signal")
		}
	}
}

func TestContextWithSignals_StopAndParentCancel(t *testing.T) {
	t.Parallel()
	ctx, stop := ContextWithSignals(context.Background())
	require.NoError(t, ctx.Err())
	stop()
	require.ErrorIs(t, ctx.Err(), context.Canceled)

	parent, cancel := context.WithCancel(context.Background())
	ctx, stop = ContextWithSignals(parent)
	defer stop()
	cancel()
	<-ctx.Done()
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}
