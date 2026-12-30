package serve

import (
	_ "embed"
	"html/template"
	"net/http"
	"path"
	"strings"

	"github.com/meraxes89/GHDrive/internal/manifest"
)

//go:embed index.html
var indexHTML string

var indexTmpl = template.Must(template.New("index").Parse(indexHTML))

type indexView struct {
	Path       string
	ParentHref string
	Entries    []indexEntryView
}

type indexEntryView struct {
	Name      string
	Href      string
	IsDir     bool
	HumanSize string
	ModTime   string
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rel, logical, ok := s.resolveLogical(r.URL.Path)
	if !ok {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	// Check if logical path is a file.
	if logical != "" {
		ent, exists, err := s.idx.Entries().Get(logical)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if exists && ent.Kind == manifest.KindFile {
			s.serveFileContent(w, r, logical, ent)
			return
		}
	}

	// Directory listing (canonical trailing slash redirect).
	if !strings.HasSuffix(r.URL.Path, "/") {
		http.Redirect(w, r, escapeHrefPath(rel, true), http.StatusMovedPermanently)
		return
	}

	items, err := s.listChildren(logical)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if len(items) == 0 && logical != "" {
		// Distinguish empty explicit dir vs non-existent path.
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

	view := indexView{
		Path:    "/" + rel,
		Entries: make([]indexEntryView, 0, len(items)),
	}
	if rel != "" {
		parent := path.Dir(rel)
		if parent == "." {
			view.ParentHref = "/"
		} else {
			view.ParentHref = escapeHrefPath(parent, true)
		}
	}
	for _, it := range items {
		view.Entries = append(view.Entries, indexEntryView{
			Name:      it.Name,
			Href:      it.Href,
			IsDir:     it.IsDir,
			HumanSize: it.HumanSize,
			ModTime:   it.ModTime.UTC().Format("2006-01-02 15:04:05 UTC"),
		})
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	ApplySecurityHeaders(w, "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src 'self' data:")
	if r.Method == http.MethodHead {
		return
	}
	if err := indexTmpl.Execute(w, view); err != nil {
		s.logger.Debug("template execute error", "err", err)
	}
}

func (s *Server) serveFileContent(w http.ResponseWriter, r *http.Request, logical string, ent manifest.FileEntry) {
	ServeRemoteFile(w, r, s.eng, s.cache, logical, ent)
}

func isDangerousWebType(ct string) bool {
	base, _, _ := strings.Cut(ct, ";")
	base = strings.TrimSpace(strings.ToLower(base))
	switch base {
	case "text/html", "image/svg+xml", "application/xhtml+xml",
		"text/javascript", "application/javascript", "text/ecmascript",
		"application/ecmascript", "text/xml", "application/xml":
		return true
	default:
		return false
	}
}

func sanitizeDispositionName(name string) string {
	name = strings.ReplaceAll(name, `"`, "_")
	name = strings.ReplaceAll(name, "\r", "_")
	name = strings.ReplaceAll(name, "\n", "_")
	return name
}
