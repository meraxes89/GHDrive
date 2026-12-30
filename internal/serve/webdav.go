package serve

import (
	"bytes"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
)

const maxPropfindBodyBytes = 64 * 1024

func (s *Server) serveWebDAV(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodOptions:
		w.Header().Set("DAV", "1")
		w.Header().Set("MS-Author-Via", "DAV")
		w.Header().Set("Allow", "OPTIONS, GET, HEAD, PROPFIND")
		w.WriteHeader(http.StatusOK)
	case http.MethodGet, http.MethodHead:
		s.serveHTTP(w, r)
	case "PROPFIND":
		s.handlePropfind(w, r)
	default:
		w.Header().Set("Allow", "OPTIONS, GET, HEAD, PROPFIND")
		http.Error(w, "read-only WebDAV server", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handlePropfind(w http.ResponseWriter, r *http.Request) {
	// Cap PROPFIND body at 64 KiB.
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxPropfindBodyBytes+1))
		if err != nil {
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}
		if len(body) > maxPropfindBodyBytes {
			http.Error(w, "request entity too large", http.StatusRequestEntityTooLarge)
			return
		}
	}

	// Reject Depth: infinity or missing Depth (RFC 4918 defaults missing Depth to infinity).
	depth := strings.TrimSpace(strings.ToLower(r.Header.Get("Depth")))
	if depth != "0" && depth != "1" {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><D:error xmlns:D="DAV:"><D:propfind-finite-depth/></D:error>`))
		return
	}

	rel, logical, ok := s.resolveLogical(r.URL.Path)
	if !ok {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="utf-8"?>` + "\n")
	buf.WriteString(`<D:multistatus xmlns:D="DAV:">` + "\n")

	// Check if target is a file.
	if logical != "" {
		ent, exists, err := s.idx.Entries().Get(logical)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if exists && ent.Kind == manifest.KindFile {
			writeDAVResponse(&buf, escapeHrefPath(rel, false), path.Base(rel), false, ent.Size, time.Unix(0, ent.ModTimeNS), fmt.Sprintf(`"%s"`, hex.EncodeToString(ent.ContentHash[:])))
			buf.WriteString(`</D:multistatus>`)
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.Header().Set("DAV", "1")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write(buf.Bytes())
			return
		}
	}

	items, err := s.listChildren(logical)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if len(items) == 0 && logical != "" {
		ent, exists, err := s.idx.Entries().Get(logical)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !exists || ent.Kind != manifest.KindDir {
			http.NotFound(w, r)
			return
		}
	}

	dispName := "/"
	if rel != "" {
		dispName = path.Base(rel)
	}
	writeDAVResponse(&buf, escapeHrefPath(rel, true), dispName, true, 0, time.Time{}, "")

	if depth == "1" {
		for _, it := range items {
			etag := ""
			if !it.IsDir {
				etag = fmt.Sprintf(`"%s"`, hex.EncodeToString(it.Entry.ContentHash[:]))
			}
			writeDAVResponse(&buf, escapeHrefPath(it.FullPath, it.IsDir), it.Name, it.IsDir, it.Size, it.ModTime, etag)
		}
	}

	buf.WriteString(`</D:multistatus>`)
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("DAV", "1")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = w.Write(buf.Bytes())
}

func writeDAVResponse(buf *bytes.Buffer, href, name string, isDir bool, size int64, modTime time.Time, etag string) {
	buf.WriteString(`<D:response><D:href>`)
	_ = xml.EscapeText(buf, []byte(href))
	buf.WriteString(`</D:href><D:propstat><D:prop><D:displayname>`)
	_ = xml.EscapeText(buf, []byte(name))
	buf.WriteString(`</D:displayname>`)
	if isDir {
		buf.WriteString(`<D:resourcetype><D:collection/></D:resourcetype>`)
	} else {
		buf.WriteString(`<D:resourcetype/>`)
		fmt.Fprintf(buf, `<D:getcontentlength>%d</D:getcontentlength>`, size)
		if etag != "" {
			buf.WriteString(`<D:getetag>`)
			_ = xml.EscapeText(buf, []byte(etag))
			buf.WriteString(`</D:getetag>`)
		}
	}
	if !modTime.IsZero() {
		fmt.Fprintf(buf, `<D:getlastmodified>%s</D:getlastmodified>`, modTime.UTC().Format(http.TimeFormat))
	}
	buf.WriteString(`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>` + "\n")
}
