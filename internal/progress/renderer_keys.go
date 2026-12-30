package progress

import (
	"log/slog"

	"github.com/meraxes89/GHDrive/internal/logx"
)

// KeyAction represents a micro-interactive hotkey action.
type KeyAction uint8

const (
	KeyNone KeyAction = iota
	KeyTogglePause
	KeyCycleVerbosity
	KeyToggleDetails
	KeyToggleHelp
	KeyCancel // q or Ctrl+C (0x03)
)

var verbosityCycle = []slog.Level{logx.LevelNotice, slog.LevelInfo, slog.LevelDebug}

func mapKeyByte(b byte) KeyAction {
	switch b {
	case 'p', 'P':
		return KeyTogglePause
	case 'v', 'V':
		return KeyCycleVerbosity
	case 'd', 'D':
		return KeyToggleDetails
	case '?':
		return KeyToggleHelp
	case 'q', 'Q', 0x03:
		return KeyCancel
	default:
		return KeyNone
	}
}

func (r *Renderer) keyLoop(ch <-chan KeyAction) {
	defer close(r.keysDone)
	for act := range ch {
		switch act {
		case KeyTogglePause:
			if r.opts.Pause != nil {
				paused := r.opts.Pause.Toggle()
				if paused {
					r.Notify("paused — finishing in-flight transfers ([p] to resume)")
				} else {
					r.Notify("resumed")
				}
			}
		case KeyCycleVerbosity:
			if r.opts.LogCore != nil {
				r.renderMu.Lock()
				r.verbosityIdx = (r.verbosityIdx + 1) % len(verbosityCycle)
				lvl := verbosityCycle[r.verbosityIdx]
				r.renderMu.Unlock()
				r.opts.LogCore.SetPrimaryLevel(lvl)
				r.Notify("log level set to " + logx.LevelString(lvl))
			}
		case KeyToggleDetails:
			r.renderMu.Lock()
			r.oneLine = !r.oneLine
			r.drawLocked(r.opts.Now())
			r.renderMu.Unlock()
		case KeyToggleHelp:
			r.renderMu.Lock()
			r.showHelp = !r.showHelp
			r.drawLocked(r.opts.Now())
			r.renderMu.Unlock()
		case KeyCancel:
			r.renderMu.Lock()
			r.stopping = true
			r.drawLocked(r.opts.Now())
			r.renderMu.Unlock()
			if r.opts.OnCancel != nil {
				r.opts.OnCancel()
			}
		}
	}
}
