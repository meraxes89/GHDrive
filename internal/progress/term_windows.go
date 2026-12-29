//go:build windows

package progress

import (
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

func getTermSize(fd uintptr) (cols, rows int, ok bool) {
	c, r, err := term.GetSize(int(fd))
	if err != nil || c <= 0 || r <= 0 {
		return 0, 0, false
	}
	return c, r, true
}

func enableVT(fd uintptr) (restore func(), ok bool) {
	h := windows.Handle(fd)
	var origMode uint32
	if err := windows.GetConsoleMode(h, &origMode); err != nil {
		return func() {}, false
	}
	newMode := origMode | windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING
	if err := windows.SetConsoleMode(h, newMode); err != nil {
		return func() {}, false
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = windows.SetConsoleMode(h, origMode)
		})
	}, true
}

func isForeground(_ uintptr) bool {
	return true
}

func watchResize(_ func()) func() {
	// Size is re-queried on each render tick.
	return func() {}
}

var (
	kernel32                       = windows.NewLazySystemDLL("kernel32.dll")
	procGetNumberOfConsoleInputEvs = kernel32.NewProc("GetNumberOfConsoleInputEvents")
	procReadConsoleInputW          = kernel32.NewProc("ReadConsoleInputW")
)

type keyEventRecord struct {
	KeyDown         int32
	RepeatCount     uint16
	VirtualKeyCode  uint16
	VirtualScanCode uint16
	UnicodeChar     uint16
	ControlKeyState uint32
}

type inputRecord struct {
	EventType uint16
	_         uint16
	Event     [16]byte
}

const eventTypeKey = 0x0001

func startKeyReader(inFD uintptr) (<-chan KeyAction, func()) {
	h := windows.Handle(inFD)
	var origMode uint32
	if err := windows.GetConsoleMode(h, &origMode); err != nil {
		return nil, func() {}
	}
	// Disable line input & echo while keeping Ctrl+C handling explicit via byte 0x03.
	rawMode := origMode &^ (windows.ENABLE_LINE_INPUT | windows.ENABLE_ECHO_INPUT | windows.ENABLE_PROCESSED_INPUT)
	if err := windows.SetConsoleMode(h, rawMode); err != nil {
		return nil, func() {}
	}

	ch := make(chan KeyAction, 8)
	stopCh := make(chan struct{})
	done := make(chan struct{})
	var once sync.Once
	var restoreOnce sync.Once
	restoreTerm := func() {
		restoreOnce.Do(func() {
			_ = windows.SetConsoleMode(h, origMode)
		})
	}

	go func() {
		defer close(done)
		defer close(ch)
		defer restoreTerm()

		ticker := time.NewTicker(40 * time.Millisecond)
		defer ticker.Stop()

		var recs [16]inputRecord
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				var avail uint32
				r1, _, _ := procGetNumberOfConsoleInputEvs.Call(uintptr(h), uintptr(unsafe.Pointer(&avail)))
				if r1 == 0 || avail == 0 {
					continue
				}
				toRead := uint32(len(recs))
				if avail < toRead {
					toRead = avail
				}
				var read uint32
				r2, _, _ := procReadConsoleInputW.Call(
					uintptr(h),
					uintptr(unsafe.Pointer(&recs[0])),
					uintptr(toRead),
					uintptr(unsafe.Pointer(&read)),
				)
				if r2 == 0 || read == 0 {
					continue
				}
				for i := uint32(0); i < read; i++ {
					if recs[i].EventType != eventTypeKey {
						continue
					}
					ke := (*keyEventRecord)(unsafe.Pointer(&recs[i].Event[0]))
					if ke.KeyDown == 0 || ke.UnicodeChar == 0 || ke.UnicodeChar > 0x7f {
						continue
					}
					act := mapKeyByte(byte(ke.UnicodeChar))
					if act == KeyNone {
						continue
					}
					select {
					case ch <- act:
					default:
					}
				}
			}
		}
	}()

	stop := func() {
		once.Do(func() {
			close(stopCh)
			<-done
			restoreTerm()
		})
	}
	return ch, stop
}
