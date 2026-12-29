package cli

import (
	"os"
	"sync"

	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/meraxes89/GHDrive/internal/progress"
)

type transferProgressHandle struct {
	renderer *progress.Renderer
	pause    *progress.PauseGate
	jsonMode bool
	streams  IOStreams
	mu       sync.Mutex
	finish   func()
}

func (rc *rootContext) startTransferProgress() *transferProgressHandle {
	gf := rc.gf
	mode := progress.ModeOff
	switch {
	case gf.jsonOut || gf.quiet || gf.noProgress:
		mode = progress.ModeOff
	case rc.streams.IsTTYErr || gf.progress:
		if gf.statsOneLine {
			mode = progress.ModeOneLine
		} else {
			mode = progress.ModeTTY
		}
	default:
		mode = progress.ModePlain
	}

	var inFD, outFD uintptr
	if f, ok := rc.streams.In.(*os.File); ok {
		inFD = f.Fd()
	}
	if f, ok := rc.streams.Err.(*os.File); ok {
		outFD = f.Fd()
	}

	pause := progress.NewPauseGate()
	var onCancel func()
	if rc.sigCtrl != nil {
		onCancel = rc.sigCtrl.trigger
	}

	r := progress.New(progress.Options{
		Mode:          mode,
		Out:           rc.streams.Err,
		InFD:          inFD,
		OutFD:         outFD,
		IsTTYIn:       rc.streams.IsTTYIn,
		IsTTYErr:      rc.streams.IsTTYErr,
		Color:         progress.DetectColor(rc.streams.IsTTYErr),
		UTF8:          progress.DetectUTF8(),
		Interactive:   !gf.noInteractive,
		Interval:      gf.progressInterval,
		PlainInterval: gf.statsInterval,
		LogCore:       rc.logCore,
		Logger:        rc.logger,
		Pause:         pause,
		OnCancel:      onCancel,
	})
	if mode == progress.ModeTTY || mode == progress.ModeOneLine {
		if rc.sigCtrl != nil {
			rc.sigCtrl.setNotify(r.Notify)
		}
	}
	r.Start()

	h := &transferProgressHandle{
		renderer: r,
		pause:    pause,
		jsonMode: gf.jsonOut,
		streams:  rc.streams,
	}
	h.finish = func() {
		if rc.sigCtrl != nil {
			rc.sigCtrl.setNotify(nil)
		}
		r.Stop(nil)
	}
	return h
}

func (h *transferProgressHandle) OnProgress(ev engine.ProgressEvent) {
	if h.jsonMode {
		h.mu.Lock()
		_ = writeNDJSON(h.streams.Out, map[string]any{
			"type":  "progress",
			"event": ev,
		})
		h.mu.Unlock()
		return
	}
	h.renderer.Update(progress.Snapshot{
		Phase:        ev.Phase,
		BytesDone:    ev.BytesDone,
		BytesTotal:   ev.BytesTotal,
		BytesWire:    ev.BytesWire,
		BytesDeduped: ev.BytesDeduped,
		FilesDone:    ev.FilesDone,
		FilesTotal:   ev.FilesTotal,
		ChecksDone:   ev.ChecksDone,
		ChecksTotal:  ev.ChecksTotal,
		FilesSkipped: ev.FilesSkipped,
		ErrorsCount:  ev.ErrorsCount,
		SpeedBPS:     ev.SpeedBPS,
		Message:      ev.Message,
		UpdatedAt:    ev.Time,
	})
	if ev.ItemID != "" {
		switch ev.ItemState {
		case "done", "error":
			h.renderer.ClearItem(ev.ItemID)
		default:
			label := ev.LogicalPath
			if label == "" {
				label = ev.ItemID
			}
			h.renderer.SetItem(progress.ActiveItem{
				ID:         ev.ItemID,
				Label:      label,
				BytesDone:  ev.ItemBytesDone,
				BytesTotal: ev.ItemBytesTotal,
				StartedAt:  ev.Time,
			})
		}
	}
}

func (h *transferProgressHandle) Close() {
	if h != nil && h.finish != nil {
		h.finish()
	}
}
