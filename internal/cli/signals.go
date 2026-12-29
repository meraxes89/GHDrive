package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// signalController coordinates OS signals (SIGINT/SIGTERM) and interactive key
// cancels (q / Ctrl+C) through one two-stage shutdown state machine:
//   - 1st trigger cancels primary (triggers S7 grace flush)
//   - 2nd trigger cancels shutdown (aborts grace flush immediately)
type signalController struct {
	mu      sync.Mutex
	count   int
	notify  func(string)
	streams IOStreams
	quiet   bool

	primaryCancel  context.CancelFunc
	shutdownCancel context.CancelFunc
}

func (sc *signalController) setNotify(fn func(string)) {
	sc.mu.Lock()
	sc.notify = fn
	sc.mu.Unlock()
}

func (sc *signalController) trigger() {
	sc.mu.Lock()
	sc.count++
	c := sc.count
	notify := sc.notify
	sc.mu.Unlock()

	if c == 1 {
		if !sc.quiet {
			msg := "interrupted — finishing in-flight commits (press Ctrl+C again to abort)..."
			if notify != nil {
				notify(msg)
			} else {
				fmt.Fprintf(sc.streams.Err, "\n%s\n", msg)
			}
		}
		sc.primaryCancel()
	} else {
		sc.shutdownCancel()
		// Guarantee exit even if the main goroutine is blocked in os.Stdin.Read().
		time.AfterFunc(150*time.Millisecond, func() {
			os.Exit(ExitInterrupted)
		})
	}
}

func signalContexts(streams IOStreams, quiet bool) (primary, shutdown context.Context, ctrl *signalController, cleanup func()) {
	primary, cancelPrimary := context.WithCancel(context.Background())
	shutdown, cancelShutdown := context.WithCancel(context.Background())
	ctrl = &signalController{
		streams:        streams,
		quiet:          quiet,
		primaryCancel:  cancelPrimary,
		shutdownCancel: cancelShutdown,
	}

	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ch:
				ctrl.trigger()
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
	return primary, shutdown, ctrl, cleanup
}
