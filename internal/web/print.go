package web

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/svc/printq"
)

// Remote printing: the documents printed on the host's RemoHop printer
// (internal/svc/printq). The gateway watches them for each host session,
// from the console's first poll until the session ends.
//
//	GET  print?c&v=N           -> {state, printer, jobs, v}, once v is not N
//	GET  print/doc?t&c&id      -> the PDF (ticket "dl"); save=1 to download it
//	POST print/done {c, id}    -> {ok}: the document leaves the host
//	POST print/open {c, id}    -> {ok}: opened with this computer's PDF
//	                              viewer (Config.OpenDocument; the
//	                              desktop app), where "here" says so
//
// state is "open" while the host's documents are watched, "" before the
// first answer, "no_print" for a host without remote printing,
// "print_refused" when the host refuses it (the "file" feature is off, or
// a grant), and "print_failed" while the watch fails otherwise.

const (
	printPoll = 25 * time.Second
	// printRetry is how long the gateway waits to watch again after a
	// refusal; printRetryFailed after another failure.
	printRetry       = 30 * time.Second
	printRetryFailed = 3 * time.Second
)

// pageJob is a document as the console gets it.
type pageJob struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	User  string `json:"user,omitempty"`
	Size  int64  `json:"size"`
	At    int64  `json:"at"` // Unix milliseconds
}

type printPage struct {
	State   string    `json:"state"`
	Printer bool      `json:"printer"`
	Jobs    []pageJob `json:"jobs"`
	V       uint64    `json:"v"`
	// Here: Open opens the document with this computer's PDF viewer
	// (print/open) rather than in a new tab.
	Here bool `json:"here,omitempty"`
}

// gwPrint is the printing of one host session.
type gwPrint struct {
	mu      sync.Mutex
	page    printPage
	changed chan struct{} // closed and replaced at every change
}

var gwPrints sync.Map // *pooled -> *gwPrint

// printOf returns p's printing, started on first use and dropped when p
// ends.
func printOf(p *pooled) *gwPrint {
	if v, ok := gwPrints.Load(p); ok {
		return v.(*gwPrint)
	}
	g := &gwPrint{changed: make(chan struct{}), page: printPage{Jobs: []pageJob{}}}
	v, loaded := gwPrints.LoadOrStore(p, g)
	if !loaded {
		go func() {
			g.run(p)
			gwPrints.Delete(p)
		}()
	}
	return v.(*gwPrint)
}

func (g *gwPrint) set(state string, st *printq.Status) {
	g.mu.Lock()
	defer g.mu.Unlock()
	pg := printPage{State: state, Printer: g.page.Printer, Jobs: g.page.Jobs, V: g.page.V + 1}
	if st != nil {
		pg.Printer, pg.Jobs = st.Printer, make([]pageJob, 0, len(st.Jobs))
		for _, j := range st.Jobs {
			pg.Jobs = append(pg.Jobs, pageJob{ID: j.ID, Title: display(j.Title), User: display(j.User), Size: j.Size, At: j.Time.UnixMilli()})
		}
	} else if state != "open" {
		pg.Printer, pg.Jobs = false, []pageJob{}
	}
	g.page = pg
	close(g.changed)
	g.changed = make(chan struct{})
}

// run watches the host's documents until p ends, watching again after a
// failure (or a reconnection).
func (g *gwPrint) run(p *pooled) {
	for {
		conn := p.current()
		var err error
		if conn != nil {
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				select {
				case <-p.stopped:
					cancel()
				case <-ctx.Done():
				}
			}()
			err = printq.WatchJobs(ctx, conn, func(st printq.Status) { g.set("open", &st) })
			cancel()
		}
		select {
		case <-p.stopped:
			return
		default:
		}
		state, wait := "print_failed", printRetryFailed
		switch {
		case err == nil && conn != nil:
			// The host ended the watch: watch again.
		case err != nil && unknownService(err):
			state, wait = "no_print", printRetry
		case err != nil:
			if _, ok := errors.AsType[*peer.RemoteError](err); ok || strings.HasPrefix(err.Error(), "remote: ") {
				state, wait = "print_refused", printRetry
			}
		}
		g.set(state, nil)
		select {
		case <-p.stopped:
			return
		case <-time.After(wait):
		}
	}
}

// handlePrintPoll answers GET /api/v1/print?c=KEY&v=N: the documents
// waiting on the host, once they differ from version N (or after a while).
func (s *Server) handlePrintPoll(w http.ResponseWriter, r *http.Request, ws *webSession) {
	q := r.URL.Query()
	v, _ := strconv.ParseUint(q.Get("v"), 10, 64)
	p, release, ok := s.conn(w, ws, q.Get("c"))
	if !ok {
		return
	}
	defer release()
	g := printOf(p)
	timer := time.NewTimer(printPoll)
	defer timer.Stop()
	for {
		g.mu.Lock()
		pg, changed := g.page, g.changed
		g.mu.Unlock()
		pg.Here = s.cfg.OpenDocument != nil
		if pg.V != v || q.Get("wait") == "0" {
			writeJSON(w, http.StatusOK, pg)
			return
		}
		select {
		case <-changed:
		case <-timer.C:
			writeJSON(w, http.StatusOK, pg)
			return
		case <-r.Context().Done():
			return
		case <-p.stopped:
			writeJSON(w, http.StatusOK, pg)
			return
		}
	}
}

// printErr is the page's error for a print call that failed.
func printErr(err error) *apiError {
	switch {
	case unknownService(err):
		return &apiError{Status: http.StatusConflict, Code: "no_print", Message: "this host's version has no remote printing; update RemoHop on it"}
	case strings.HasPrefix(err.Error(), "remote: "):
		return &apiError{Status: http.StatusConflict, Code: "host_refused", Message: display(strings.TrimPrefix(err.Error(), "remote: "))}
	}
	return classify(err)
}

// handlePrintDoc answers GET /api/v1/print/doc: the document, to show in
// the browser (which prints it) or, with save=1, to download.
func (s *Server) handlePrintDoc(w http.ResponseWriter, r *http.Request) {
	ws := s.ticketAuth(w, r, "dl", false)
	if ws == nil {
		return
	}
	q := r.URL.Query()
	p, release, aerr := ws.acquire(q.Get("c"), s.now)
	if aerr != nil {
		writeErr(w, aerr)
		return
	}
	defer release()
	conn := p.current()
	if conn == nil {
		writeErr(w, &apiError{Status: http.StatusConflict, Code: "not_connected", Message: "not connected to the host"})
		return
	}
	job, rd, err := printq.OpenJob(r.Context(), conn, q.Get("id"))
	if err != nil {
		writeErr(w, printErr(err))
		return
	}
	defer rd.Close()
	h := w.Header()
	h.Set("Content-Length", strconv.FormatInt(job.Size, 10))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	name := job.Title
	if !strings.HasSuffix(strings.ToLower(name), ".pdf") {
		name += ".pdf"
	}
	if q.Get("save") == "1" {
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", contentDisposition(name))
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	} else {
		// The browser's own PDF viewer shows it; nosniff keeps the type.
		h.Set("Content-Type", "application/pdf")
		h.Set("Content-Disposition", "inline"+strings.TrimPrefix(contentDisposition(name), "attachment"))
	}
	io.Copy(w, rd)
}

// handlePrintDone answers POST /api/v1/print/done {c, id}.
func (s *Server) handlePrintDone(w http.ResponseWriter, r *http.Request, ws *webSession) {
	var req struct {
		C  string `json:"c"`
		ID string `json:"id"`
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
	conn := p.current()
	if conn == nil {
		writeErr(w, &apiError{Status: http.StatusConflict, Code: "not_connected", Message: "not connected to the host"})
		return
	}
	if err := printq.DoneJob(r.Context(), conn, req.ID); err != nil {
		writeErr(w, printErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handlePrintOpen answers POST /api/v1/print/open {c, id}: the document
// opened with this computer's own PDF viewer (Config.OpenDocument).
func (s *Server) handlePrintOpen(w http.ResponseWriter, r *http.Request, ws *webSession) {
	if s.cfg.OpenDocument == nil {
		writeErr(w, &apiError{Status: http.StatusNotFound, Code: "not_found", Message: "documents are opened in the browser here"})
		return
	}
	var req struct {
		C  string `json:"c"`
		ID string `json:"id"`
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
	conn := p.current()
	if conn == nil {
		writeErr(w, &apiError{Status: http.StatusConflict, Code: "not_connected", Message: "not connected to the host"})
		return
	}
	job, rd, err := printq.OpenJob(r.Context(), conn, req.ID)
	if err != nil {
		writeErr(w, printErr(err))
		return
	}
	defer rd.Close()
	// Only a PDF goes to the PDF viewer, whatever the host says: the
	// host's queue takes only PDF, but this side does not rely on it.
	br := bufio.NewReaderSize(io.LimitReader(rd, min(job.Size, printq.MaxJobSize)), 1024)
	head, _ := br.Peek(1024)
	if !bytes.Contains(head, []byte("%PDF-")) {
		writeErr(w, &apiError{Status: http.StatusConflict, Code: "not_pdf", Message: "the host sent a document that is not a PDF"})
		return
	}
	if err := s.cfg.OpenDocument(display(job.Title), br); err != nil {
		writeErr(w, &apiError{Status: http.StatusInternalServerError, Code: "open_failed", Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
