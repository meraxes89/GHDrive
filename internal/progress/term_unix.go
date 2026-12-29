//go:build !windows

package progress

import (
	"os"
	"os/signal"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func getTermSize(fd uintptr) (cols, rows int, ok bool) {
	c, r, err := term.GetSize(int(fd))
	if err != nil || c <= 0 || r <= 0 {
		return 0, 0, false
	}
	return c, r, true
}

func enableVT(_ uintptr) (restore func(), ok bool) {
	return func() {}, true
}

func isForeground(fd uintptr) bool {
	pgrp, err := unix.IoctlGetInt(int(fd), unix.TIOCGPGRP)
	if err != nil {
		return false
	}
	return pgrp == unix.Getpgrp()
}

func watchResize(notify func()) func() {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGWINCH)
	done := make(chan struct{})
	var once sync.Once
	go func() {
		for {
			select {
			case <-sigCh:
				notify()
			case <-done:
				return
			}
		}
	}()
	return func() {
		once.Do(func() {
			signal.Stop(sigCh)
			close(done)
		})
	}
}

// startKeyReader puts stdin into raw mode and listens via unix.Poll + stop-pipe
// so Stop() returns immediately with zero leaked goroutines and never sets O_NONBLOCK on stdin.
func startKeyReader(inFD uintptr) (<-chan KeyAction, func()) {
	if !isForeground(inFD) {
		return nil, func() {}
	}
	origState, err := term.MakeRaw(int(inFD))
	if err != nil {
		return nil, func() {}
	}
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		_ = term.Restore(int(inFD), origState)
		return nil, func() {}
	}

	ch := make(chan KeyAction, 8)
	done := make(chan struct{})
	var once sync.Once
	var restoreOnce sync.Once
	restoreTerm := func() {
		restoreOnce.Do(func() {
			_ = term.Restore(int(inFD), origState)
		})
	}

	go func() {
		defer close(done)
		defer close(ch)
		defer restoreTerm()
		defer pipeR.Close()

		fds := []unix.PollFd{
			{Fd: int32(inFD), Events: unix.POLLIN},
			{Fd: int32(pipeR.Fd()), Events: unix.POLLIN},
		}
		var buf [16]byte
		for {
			n, err := unix.Poll(fds, -1)
			if err != nil {
				if err == unix.EINTR {
					continue
				}
				return
			}
			if n <= 0 {
				continue
			}
			if fds[1].Revents != 0 {
				return
			}
			if fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
				return
			}
			if fds[0].Revents&unix.POLLIN == 0 {
				continue
			}
			nr, rerr := unix.Read(int(inFD), buf[:])
			if rerr != nil {
				if rerr == unix.EINTR {
					continue
				}
				return
			}
			if nr == 0 {
				return
			}
			for _, b := range buf[:nr] {
				act := mapKeyByte(b)
				if act == KeyNone {
					continue
				}
				select {
				case ch <- act:
				default:
				}
			}
		}
	}()

	stop := func() {
		once.Do(func() {
			_, _ = pipeW.Write([]byte{1})
			_ = pipeW.Close()
			<-done
			restoreTerm()
		})
	}
	return ch, stop
}
