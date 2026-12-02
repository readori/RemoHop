package web

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/svc/clip"
	"github.com/readori/RemoHop/internal/svc/hint"
	"github.com/readori/RemoHop/internal/svc/screenshot"
	"github.com/readori/RemoHop/internal/svc/sysinfo"
)

const maxClipBody = 8 << 20

// handleClipGet fetches the remote clipboard on an explicit button press.
// Text is returned; an image is reported by size only.
func (s *Server) handleClipGet(w http.ResponseWriter, r *http.Request, ws *webSession) {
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
	c, err := clip.GetWith(r.Context(), p.current(), clip.CallOptions{NoHistory: true})
	switch {
	case unknownService(err):
		writeErr(w, &apiError{Status: http.StatusConflict, Code: "no_clipboard", Message: "this device has no clipboard to read"})
	case errors.Is(err, clip.ErrEmpty):
		writeJSON(w, http.StatusOK, map[string]any{"kind": "empty"})
	case err != nil:
		writeErr(w, classify(err))
	case c.Kind == clip.KindText:
		writeJSON(w, http.StatusOK, map[string]any{"kind": "text", "text": c.String()})
	default:
		// The page does not render remote images from the clipboard;
		// the Info tab's screenshot is the way to look at a screen.
		writeJSON(w, http.StatusOK, map[string]any{"kind": "image", "size": len(c.Data), "png": base64.StdEncoding.EncodeToString(c.Data)})
	}
}

func (s *Server) handleClipSet(w http.ResponseWriter, r *http.Request, ws *webSession) {
	var req struct {
		C    string `json:"c"`
		Text string `json:"text"`
	}
	if aerr := readJSON(w, r, &req, maxClipBody); aerr != nil {
		writeErr(w, aerr)
		return
	}
	if req.Text == "" || !utf8.ValidString(req.Text) {
		writeErr(w, &apiError{Status: http.StatusBadRequest, Code: "bad_request", Message: "nothing to send"})
		return
	}
	p, release, ok := s.conn(w, ws, req.C)
	if !ok {
		return
	}
	defer release()
	err := clip.SetWith(r.Context(), p.current(), clip.Text(req.Text), clip.CallOptions{NoHistory: true})
	if unknownService(err) {
		// A phone shares its screen but has no clipboard service; it
		// takes short text notes, which it shows as a notification.
		if herr := hint.Send(r.Context(), p.current(), req.Text); herr != nil {
			writeErr(w, hintError(herr))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "as": "hint"})
		return
	}
	if err != nil {
		writeErr(w, classify(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// unknownService reports whether err is the host's answer that it does
// not serve the service at all.
func unknownService(err error) bool {
	re, ok := errors.AsType[*peer.RemoteError](err)
	return ok && re.Message == peer.ErrUnknownService
}

// hintError is the page's error for a text note the host did not take.
func hintError(err error) *apiError {
	mk := func(status int, code, msg string) *apiError {
		return &apiError{Status: status, Code: code, Message: msg}
	}
	switch {
	case unknownService(err):
		return mk(http.StatusConflict, "no_clipboard", "this device has no clipboard and takes no text notes")
	case errors.Is(err, hint.ErrOff):
		return mk(http.StatusConflict, "hints_off", "the device does not accept text notes")
	case errors.Is(err, hint.ErrTooLong):
		return mk(http.StatusBadRequest, "hint_too_long", fmt.Sprintf("a text note can be at most %d characters", hint.MaxRunes))
	case errors.Is(err, hint.ErrTooFast):
		return mk(http.StatusTooManyRequests, "hint_too_fast", "wait a few seconds before the next note")
	}
	return classify(err)
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request, ws *webSession) {
	p, release, ok := s.conn(w, ws, r.URL.Query().Get("c"))
	if !ok {
		return
	}
	defer release()
	info, err := sysinfo.Get(r.Context(), p.current())
	if err != nil {
		writeErr(w, classify(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"info": info, "conn": p.snapshot()})
}

func (s *Server) handleScreenshot(w http.ResponseWriter, r *http.Request, ws *webSession) {
	p, release, ok := s.conn(w, ws, r.URL.Query().Get("c"))
	if !ok {
		return
	}
	defer release()
	display, _ := strconv.Atoi(r.URL.Query().Get("display"))
	img, err := screenshot.Capture(r.Context(), p.current(), screenshot.Options{Display: display, Format: screenshot.PNG})
	if err != nil {
		writeErr(w, classify(err))
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Write(img.Data)
}

// PendingAttempts counts the connection attempts that have not finished:
// dialing, or waiting for the host's owner to approve. The phone apps keep
// their process alive for them as for an open session.
func (s *Server) PendingAttempts() int {
	s.mu.Lock()
	sessions := make([]*webSession, 0, len(s.sessions))
	for _, ws := range s.sessions {
		sessions = append(sessions, ws)
	}
	s.mu.Unlock()
	n := 0
	for _, ws := range sessions {
		ws.mu.Lock()
		for _, a := range ws.attempts {
			if !a.finished() {
				n++
			}
		}
		ws.mu.Unlock()
	}
	return n
}
