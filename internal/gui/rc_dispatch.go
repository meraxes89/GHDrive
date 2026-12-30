package gui

import (
	"fmt"
	"net/http"
)

type rcHandlerFunc func(s *Server, w http.ResponseWriter, r *http.Request, params map[string]any)

// rcAdapter maps rclone RC JSON-RPC endpoints onto the HTTP-free VaultService
// using a flat route table of stateless handler functions.
type rcAdapter struct {
	server *Server
	routes map[string]rcHandlerFunc
}

func newRCAdapter(s *Server) *rcAdapter {
	return &rcAdapter{
		server: s,
		routes: map[string]rcHandlerFunc{
			// Hard-disabled dangerous calls (501 so rclone-web doesn't treat 403 as logout).
			"core/command": func(_ *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
				writeRCError(w, http.StatusNotImplemented, "core/command is disabled for security")
			},

			// Unsupported rclone subsystems.
			"mount/listmounts": rcMountEmpty,
			"mount/types":      rcMountEmpty,
			"mount/mount":      rcMountDisabled,
			"mount/unmount":    rcMountDisabled,
			"config/create":    rcConfigDisabled,
			"config/update":    rcConfigDisabled,
			"config/delete":    rcConfigDisabled,
			"config/paths":     rcConfigDisabled,
			"config/setpath":   rcConfigDisabled,
			"config/providers": rcConfigDisabled,

			// Auth & discovery.
			"noopauth":           rcNoopAuth,
			"core/version":       rcVersion,
			"config/listremotes": rcListRemotes,
			"config/dump":        rcConfigDump,
			"config/get":         rcConfigGet,
			"core/disks":         rcDisks,

			// Options (only bwlimit is mutable).
			"options/get":  rcOptionsGet,
			"options/info": rcOptionsInfo,
			"options/set":  rcOptionsSet,

			// Vault usage & browsing.
			"operations/about": rcAbout,
			"operations/list":  rcList,
			"operations/stat":  rcStat,

			// Ephemeral download bridge.
			"serve/list":  rcServeList,
			"serve/types": rcServeTypes,
			"serve/start": rcServeStart,
			"serve/stop":  rcServeStop,

			// Jobs & live stats.
			"job/status":       rcJobStatus,
			"job/stop":         rcJobStop,
			"core/stats":       rcCoreStats,
			"core/transferred": rcTransferred,

			// On-demand vault sync.
			"ghdrive/sync": rcSync,

			// Mutating operations.
			"operations/mkdir":      rcMkdir,
			"operations/deletefile": rcDeleteFile,
			"operations/purge":      rcPurge,
			"operations/movefile":   rcMoveFile,
			"operations/copyfile":   rcCopyFile,
			"sync/copy":             func(s *Server, w http.ResponseWriter, r *http.Request, p map[string]any) { rcSyncTransfer(s, w, r, p, false) },
			"sync/move":             func(s *Server, w http.ResponseWriter, r *http.Request, p map[string]any) { rcSyncTransfer(s, w, r, p, true) },
		},
	}
}

func (a *rcAdapter) dispatch(w http.ResponseWriter, r *http.Request, call string, params map[string]any) {
	h, ok := a.routes[call]
	if !ok {
		writeRCError(w, http.StatusNotFound, fmt.Sprintf("unknown RC endpoint: %s", call))
		return
	}
	h(a.server, w, r, params)
}
