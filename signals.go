package jorb

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// ContextWithSignals returns a context for [Processor.Exec] that is canceled when the program is asked to
// stop, by Ctrl-C (SIGINT) or by SIGTERM, which is what kill and most service managers send.
//
// Exec then returns, and the program can save the run by calling [JsonSerializer.Close]:
//
//	ctx, stop := jorb.ContextWithSignals(context.Background())
//	defer stop()
//
//	err := p.Exec(ctx, run)
//	serializer.Close()
//
// Only the first signal is caught. A second one ends the program at once, so an Exec function that is stuck
// can't keep it from being stopped.
//
// Calling stop cancels the context and gives signals their normal effect back.
func ContextWithSignals(parent context.Context) (ctx context.Context, stop context.CancelFunc) {
	ctx, stop = signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	// NotifyContext keeps swallowing signals until stop is called, so call it as soon as the first one arrives.
	context.AfterFunc(ctx, stop)
	return ctx, stop
}
