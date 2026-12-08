// Package printq is remote printing: what is printed on the host's RemoHop
// printer comes out on the viewer's computer.
//
// The host side is a printer (printer.go): an IPP server on the loopback
// address that CUPS or the Windows print spooler sends documents to, which keeps them in a queue
// (queue.go). The print service hands them to viewers.
package printq

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/readori/RemoHop/internal/grant"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/wire"
)

// Service ("print") hands the documents printed on the host's RemoHop
// printer to a viewer. It belongs to the "file" feature: a document is a
// file of the host's.
//
// The opener's request is {"op": "watch"|"get"|"done", "id"}:
//
//   - watch: the host answers {"ready": true, "printer": bool, "jobs": [...]}
//     (printer: whether the printer is installed), then {"jobs": [...]}
//     each time the list of waiting documents changes, until the client
//     closes the stream.
//   - get: the host answers {"job": {...}}, followed by the document's
//     job.size bytes. The document stays in the queue.
//   - done: the host removes the document from the queue, and answers {}.
//
// An error is {"error"}; for watch it ends the stream.
const Service = "print"

func init() {
	perm.Register(Service, perm.File)
	peer.Handle(Service, func(ctx context.Context, conn *peer.Conn, s peer.Stream, raw json.RawMessage) error {
		q, installed := activeQueue()
		return serve(ctx, conn, s, raw, q, installed)
	})
	hostd.RegisterExtension(runPrinter)
}

type request struct {
	Op string `json:"op"`
	ID string `json:"id,omitempty"`
}

type message struct {
	Error   string `json:"error,omitempty"`
	Ready   bool   `json:"ready,omitempty"`
	Printer bool   `json:"printer,omitempty"`
	Jobs    []Job  `json:"jobs,omitempty"`
	Job     *Job   `json:"job,omitempty"`
}

// oneShot bounds get's header and done; stall bounds a pause while a
// document is sent.
const (
	oneShot = 30 * time.Second
	stall   = time.Minute
)

// Serve is the print service of a host whose queue is q (nil: none), and
// whose printer is installed or not: for a host that serves its services
// from a registry of its own (tests).
func Serve(q *Queue, installed bool) peer.Handler {
	return func(ctx context.Context, conn *peer.Conn, s peer.Stream, raw json.RawMessage) error {
		return serve(ctx, conn, s, raw, q, installed)
	}
}

func serve(ctx context.Context, conn *peer.Conn, s peer.Stream, raw json.RawMessage, q *Queue, installed bool) error {
	var req request
	if err := peer.DecodeReq(raw, &req); err != nil {
		return wire.WriteJSON(s, message{Error: "bad request: " + err.Error()})
	}
	if g := grant.Of(conn); g != nil {
		return wire.WriteJSON(s, message{Error: (&grant.Refusal{Grant: g.Name(), What: "printed documents",
			Why: "a grant gives files through the file service only"}).Error()})
	}
	switch req.Op {
	case "watch":
		return watch(ctx, s, q, installed)
	case "get":
		s.SetDeadline(time.Now().Add(oneShot))
		if q == nil {
			return wire.WriteJSON(s, message{Error: errNoJob.Error()})
		}
		job, f, err := q.Open(req.ID)
		if err != nil {
			return wire.WriteJSON(s, message{Error: err.Error()})
		}
		defer f.Close()
		if err := wire.WriteJSON(s, message{Job: &job}); err != nil {
			return err
		}
		_, err = io.CopyN(stallWriter{s}, f, job.Size)
		return err
	case "done":
		s.SetDeadline(time.Now().Add(oneShot))
		if q == nil {
			return wire.WriteJSON(s, message{Error: errNoJob.Error()})
		}
		if err := q.Remove(req.ID); err != nil {
			return wire.WriteJSON(s, message{Error: err.Error()})
		}
		return wire.WriteJSON(s, message{})
	}
	return wire.WriteJSON(s, message{Error: "unknown print operation " + req.Op})
}

// stallWriter fails a write that waits longer than stall for the peer.
type stallWriter struct{ s peer.Stream }

func (w stallWriter) Write(p []byte) (int, error) {
	w.s.SetWriteDeadline(time.Now().Add(stall))
	return w.s.Write(p)
}

func watch(ctx context.Context, s peer.Stream, q *Queue, installed bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The client ends the watch by closing its side.
	go func() {
		defer cancel()
		var m request
		for wire.ReadJSON(s, &m) == nil {
		}
	}()
	if q == nil {
		if err := wire.WriteJSON(s, message{Ready: true, Jobs: []Job{}}); err != nil {
			return err
		}
		<-ctx.Done()
		return nil
	}
	changed := q.Changed()
	if err := wire.WriteJSON(s, message{Ready: true, Printer: installed, Jobs: q.List()}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		}
		changed = q.Changed()
		if err := wire.WriteJSON(s, message{Jobs: q.List()}); err != nil {
			return err
		}
	}
}

// ---- client ----

// Status is what WatchJobs reports.
type Status struct {
	// Printer says whether the host's printer is installed.
	Printer bool
	Jobs    []Job
}

// WatchJobs calls fn with the documents waiting on the host each time they
// change, until ctx ends (nil) or the watch fails.
func WatchJobs(ctx context.Context, conn *peer.Conn, fn func(Status)) error {
	s, err := conn.Open(ctx, Service, request{Op: "watch"})
	if err != nil {
		return err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, s.Reset)
	defer stop()
	var st Status
	for {
		var m message
		if err := wire.ReadJSON(s, &m); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return err
		}
		if m.Error != "" {
			return errors.New("remote: " + m.Error)
		}
		if m.Ready {
			st.Printer = m.Printer
		}
		st.Jobs = m.Jobs
		if st.Jobs == nil {
			st.Jobs = []Job{}
		}
		fn(st)
	}
}

// OpenJob starts reading a waiting document: its description, and the
// document itself, which the caller closes.
func OpenJob(ctx context.Context, conn *peer.Conn, id string) (Job, io.ReadCloser, error) {
	s, err := conn.Open(ctx, Service, request{Op: "get", ID: id})
	if err != nil {
		return Job{}, nil, err
	}
	stop := context.AfterFunc(ctx, s.Reset)
	fail := func(err error) (Job, io.ReadCloser, error) {
		stop()
		s.Close()
		return Job{}, nil, err
	}
	s.SetReadDeadline(time.Now().Add(oneShot))
	var m message
	if err := wire.ReadJSON(s, &m); err != nil {
		return fail(ctxErr(ctx, err))
	}
	if m.Error != "" {
		return fail(errors.New("remote: " + m.Error))
	}
	if m.Job == nil || m.Job.Size < 0 || m.Job.Size > MaxJobSize {
		return fail(errors.New("the host described the document wrongly"))
	}
	return *m.Job, &jobReader{ctx: ctx, s: s, stop: stop, left: m.Job.Size}, nil
}

// jobReader reads a document's bytes, and fails if fewer come.
type jobReader struct {
	ctx  context.Context
	s    peer.Stream
	stop func() bool
	left int64
}

func (r *jobReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	r.s.SetReadDeadline(time.Now().Add(stall))
	n, err := r.s.Read(p)
	r.left -= int64(n)
	if err == io.EOF && r.left > 0 {
		err = io.ErrUnexpectedEOF
	}
	if err != nil && err != io.EOF {
		err = ctxErr(r.ctx, err)
	}
	return n, err
}

func (r *jobReader) Close() error {
	r.stop()
	return r.s.Close()
}

// GetJob copies a waiting document to w.
func GetJob(ctx context.Context, conn *peer.Conn, id string, w io.Writer) (Job, error) {
	job, rd, err := OpenJob(ctx, conn, id)
	if err != nil {
		return Job{}, err
	}
	defer rd.Close()
	if _, err := io.Copy(w, rd); err != nil {
		return Job{}, err
	}
	return job, nil
}

// DoneJob removes a document from the host's queue.
func DoneJob(ctx context.Context, conn *peer.Conn, id string) error {
	s, err := conn.Open(ctx, Service, request{Op: "done", ID: id})
	if err != nil {
		return err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, s.Reset)
	defer stop()
	s.SetReadDeadline(time.Now().Add(oneShot))
	var m message
	if err := wire.ReadJSON(s, &m); err != nil {
		return ctxErr(ctx, err)
	}
	if m.Error != "" {
		return errors.New("remote: " + m.Error)
	}
	return nil
}

func ctxErr(ctx context.Context, err error) error {
	if ce := ctx.Err(); ce != nil {
		return ce
	}
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}
