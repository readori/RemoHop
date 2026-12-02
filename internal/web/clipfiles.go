package web

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/svc/clip"
)

// Files by drag and drop and by copy and paste on the Desktop tab; see
// docs/design/desktop-file-transfer.md. The files themselves go through
// files/upload and files/download like the Files tab's; these calls only
// find where they go and put them on (or learn them from) the host's
// clipboard.
//
//	GET  files/dest?c                   -> {dir, sep}: the host's Downloads
//	POST files/clip/stage {c}           -> {dir, sep}: a new staging folder
//	POST files/clip/set   {c, paths}    -> {ok}: those files on the host's clipboard
//	desktop WebSocket: host_files{on}   -> {"type":"host_files","files":[...]}
//	                                       or {"type":"host_files","error","code"}

// handleFilesDest answers where files dropped on the picture go: the host
// user's Downloads folder (the file service's userdir, as the standalone
// viewer uses), or the home folder of a host that predates it.
func (s *Server) handleFilesDest(w http.ResponseWriter, r *http.Request, ws *webSession) {
	c, release, ok := s.fsFor(w, r, ws, r.URL.Query().Get("c"))
	if !ok {
		return
	}
	defer release()
	ctx := r.Context()
	dir, err := c.DownloadsDir(ctx)
	if errors.Is(err, syscall.ENOSYS) {
		info, ierr := c.Info(ctx)
		dir, err = info.Home, ierr
		if err == nil && dir == "" {
			err = syscall.ENOENT
		}
	}
	if err != nil {
		writeErr(w, classify(err))
		return
	}
	if !utf8.ValidString(dir) {
		writeErr(w, &apiError{Status: http.StatusConflict, Code: "bad_name", Message: "the host's Downloads folder has a name the page cannot use"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dir": dir, "sep": sepOf(dir)})
}

// clipFilesErr is the page's error for a clip.files call that failed.
func clipFilesErr(err error) *apiError {
	switch {
	case unknownService(err):
		return &apiError{Status: http.StatusConflict, Code: "no_file_clipboard",
			Message: "this host's version cannot put files on its clipboard; update RemoHop on it"}
	case strings.Contains(err.Error(), clip.ErrNoFileClipboard.Error()):
		return &apiError{Status: http.StatusConflict, Code: "no_file_clipboard", Message: cli.Sanitize(strings.TrimPrefix(err.Error(), "remote: "))}
	case strings.HasPrefix(err.Error(), "remote: "):
		// The host's own words: a refused path, a grant.
		return &apiError{Status: http.StatusConflict, Code: "host_refused", Message: cli.Sanitize(strings.TrimPrefix(err.Error(), "remote: "))}
	}
	return classify(err)
}

func (s *Server) handleClipStage(w http.ResponseWriter, r *http.Request, ws *webSession) {
	var req struct {
		C string `json:"c"`
	}
	if aerr := readJSON(w, r, &req, 1024); aerr != nil {
		writeErr(w, aerr)
		return
	}
	p, release, ok := s.conn(w, ws, req.C)
	if !ok {
		return
	}
	defer release()
	dir, err := clip.StageFiles(r.Context(), p.current())
	if err != nil {
		writeErr(w, clipFilesErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dir": dir, "sep": sepOf(dir)})
}

func (s *Server) handleClipSetFiles(w http.ResponseWriter, r *http.Request, ws *webSession) {
	var req struct {
		C     string   `json:"c"`
		Paths []string `json:"paths"`
	}
	if aerr := readJSON(w, r, &req, 1<<20); aerr != nil {
		writeErr(w, aerr)
		return
	}
	if len(req.Paths) == 0 || len(req.Paths) > clip.MaxClipFiles {
		writeErr(w, &apiError{Status: http.StatusBadRequest, Code: "bad_request", Message: "no files, or too many"})
		return
	}
	p, release, ok := s.conn(w, ws, req.C)
	if !ok {
		return
	}
	defer release()
	if err := clip.SetFiles(r.Context(), p.current(), req.Paths); err != nil {
		writeErr(w, clipFilesErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// hostFile is a file on the host's clipboard as the page gets it: the raw
// path for files/download, the name made harmless to show.
type hostFile struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	Dir  bool   `json:"dir,omitempty"`
}

func pageHostFiles(files []clip.HostFile) []hostFile {
	out := []hostFile{}
	for _, f := range files {
		// A path that is not UTF-8 cannot travel back to files/download.
		if !utf8.ValidString(f.Path) {
			continue
		}
		out = append(out, hostFile{Name: display(f.Name), Path: f.Path, Size: f.Size, Dir: f.Dir})
	}
	return out
}

// hostFilesWatch relays the files copied on the host to the desktop page
// while the page asks for them (host_files{on}): only while its Desktop
// tab shows, since every look at the clipboard runs a helper on the host.
type hostFilesWatch struct {
	ctx  context.Context
	conn *peer.Conn
	send func(any) error

	mu     sync.Mutex
	cancel context.CancelFunc
}

func (h *hostFilesWatch) set(on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !on {
		if h.cancel != nil {
			h.cancel()
			h.cancel = nil
		}
		return
	}
	if h.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(h.ctx)
	h.cancel = cancel
	go func() {
		err := clip.WatchFiles(ctx, h.conn, nil, func(files []clip.HostFile) {
			h.send(map[string]any{"type": "host_files", "files": pageHostFiles(files)})
		})
		h.mu.Lock()
		mine := ctx.Err() == nil
		if mine {
			h.cancel = nil
		}
		h.mu.Unlock()
		cancel()
		if err != nil && mine {
			ae := clipFilesErr(err)
			if re, ok := errors.AsType[*peer.RemoteError](err); ok && re.Message != peer.ErrUnknownService {
				ae = classify(err) // the stream refused: feature_off, a grant
			}
			h.send(map[string]any{"type": "host_files", "error": ae.Message, "code": ae.Code})
		}
	}()
}
