package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

// signalContexts installs a two-stage SIGINT/SIGTERM handler:
//   - 1st signal cancels primary (triggers S7 grace flush)
//   - 2nd signal cancels shutdown (aborts grace flush immediately)
func signalContexts(streams IOStreams, quiet bool) (primary, shutdown context.Context, cleanup func()) {
	primary, cancelPrimary := context.WithCancel(context.Background())
	shutdown, cancelShutdown := context.WithCancel(context.Background())

	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)

	done := make(chan struct{})
	go func() {
		defer close(done)
		count := 0
		for {
			select {
			case <-ch:
				count++
				if count == 1 {
					if !quiet {
						fmt.Fprintln(streams.Err, "\ninterrupted — finishing in-flight commits (press Ctrl+C again to abort)...")
					}
					cancelPrimary()
				} else {
					cancelShutdown()
					return
				}
			case <-shutdown.Done():
				return
			}
		}
	}()

	cleanup = func() {
		signal.Stop(ch)
		cancelPrimary()
		cancelShutdown()
		<-done
	}
	return primary, shutdown, cleanup
}
