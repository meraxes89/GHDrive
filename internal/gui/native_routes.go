package gui

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// handleNativeRoute is the mount seam for native GHDrive /api/* endpoints
// (SSE /api/events, batch ops, streaming zip, previews) alongside /rc/*.
func (s *Server) handleNativeRoute(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path == "/api/events" && r.Method == http.MethodGet {
		s.handleSSEEvents(w, r)
		return true
	}
	return false
}

func (s *Server) handleSSEEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeRCError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ch := s.bus.Subscribe(r.Context())
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			raw, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Kind, raw)
			flusher.Flush()
		}
	}
}
