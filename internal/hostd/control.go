package hostd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/auth"
)

// controlSocket is the running host's local control channel: a Unix socket
// in the config directory. The directory is mode 0700 and the socket 0600,
// so only the user the host runs as can reach it; that is the whole access
// control. It carries one JSON request and one JSON reply per connection.
//
// On Windows the channel is a named pipe instead, named after the config
// directory and open to the same user (control_windows.go).
const controlSocket = "host.sock"

type controlRequest struct {
	Op    string `json:"op"` // status | approvals | decide | otp | otp-new | grants | panic | sessions | disconnect
	N     int    `json:"n,omitempty"`
	Allow bool   `json:"allow,omitempty"`
	// All, for panic: end every session, not only granted ones.
	All bool `json:"all,omitempty"`
	// Args are the arguments of a request served by a registered control
	// operation (RegisterControl).
	Args json.RawMessage `json:"args,omitempty"`
}

type controlReply struct {
	Error     string     `json:"error,omitempty"`
	Status    *Status    `json:"status,omitempty"`
	Approvals []Approval `json:"approvals,omitempty"`
	Password  string     `json:"password,omitempty"`
	// Closed is how many sessions a grants, panic or disconnect request ended.
	Closed int `json:"closed,omitempty"`
	// Sessions answers a sessions request.
	Sessions []ControlSession `json:"sessions,omitempty"`
	// Result answers a request served by a registered control operation.
	Result json.RawMessage `json:"result,omitempty"`
}

// controlLimit bounds one control request. A chat message (internal/svc/chat)
// is the largest: 2000 characters of up to 4 bytes, escaped.
const controlLimit = 16 << 10

// ControlFunc serves a control operation registered with RegisterControl:
// args are the request's arguments as the caller sent them, and the
// result is sent back as JSON.
type ControlFunc func(h *Host, args json.RawMessage) (any, error)

var controlOps sync.Map // op -> ControlFunc

// RegisterControl adds an operation to the running host's control channel,
// for a feature built on top of the host (it cannot be imported here) that
// a local command talks to: see ControlCall. Call it from init(). The
// channel is open only to the user the host runs as.
func RegisterControl(op string, fn ControlFunc) {
	if _, dup := controlOps.LoadOrStore(op, fn); dup {
		panic("hostd: control operation " + op + " registered twice")
	}
}

// ControlCall sends a request for a registered control operation to the
// host running on dir and decodes its result into out (which may be nil).
func ControlCall(dir, op string, args, out any) error {
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	rep, err := controlCall(dir, controlRequest{Op: op, Args: raw})
	if err != nil {
		return err
	}
	if out == nil || len(rep.Result) == 0 {
		return nil
	}
	return json.Unmarshal(rep.Result, out)
}

// ControlSession is a live session as the control channel reports it (the
// desktop app shows the RemoHop service's sessions with it, and can end them).
type ControlSession struct {
	ID       int       `json:"id"`
	Peer     string    `json:"peer"`             // pairing name or key fingerprint
	Device   string    `json:"device,omitempty"` // the name the client gave itself
	Identity string    `json:"identity"`
	From     string    `json:"from"`
	Path     string    `json:"path"`
	Since    time.Time `json:"since"`
	// Authorizer and Grant are set for sessions an Authorizer admitted.
	Authorizer string `json:"authorizer,omitempty"`
	Grant      string `json:"grant,omitempty"`
}

// serveControl answers control requests until ctx ends. Not being able to
// listen (a config directory path too long for a socket address, say) only
// costs the commands that talk to the running host.
func (h *Host) serveControl(ctx context.Context) {
	ln, err := listenControl(h.dir)
	if err != nil {
		h.log.Warn("no local control socket: `remohop host approve` and `remohop host otp` will not work", "err", err)
		return
	}
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	backoff := 5 * time.Millisecond
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			// A passing error (too many open files, say) must not end
			// `remohop host approve`, `otp` and `sessions` until the
			// daemon restarts: wait a little and accept again.
			h.log.Warn("control socket: accept failed; retrying", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, time.Second)
			continue
		}
		backoff = 5 * time.Millisecond
		go func() {
			defer c.Close()
			c.SetDeadline(time.Now().Add(5 * time.Second))
			var req controlRequest
			if err := json.NewDecoder(&limitedConn{c, controlLimit}).Decode(&req); err != nil {
				return
			}
			json.NewEncoder(c).Encode(h.control(req))
		}()
	}
}

// limitedConn bounds what is read from a control client.
type limitedConn struct {
	net.Conn
	left int
}

func (l *limitedConn) Read(p []byte) (int, error) {
	if l.left <= 0 {
		return 0, errors.New("request too large")
	}
	if len(p) > l.left {
		p = p[:l.left]
	}
	n, err := l.Conn.Read(p)
	l.left -= n
	return n, err
}

func (h *Host) control(req controlRequest) controlReply {
	switch req.Op {
	case "status":
		st := h.Status()
		return controlReply{Status: &st}
	case "approvals":
		return controlReply{Approvals: h.Pending()}
	case "decide":
		if req.N <= 0 {
			return controlReply{Error: "name the request to answer by its number"}
		}
		a, err := h.DecideShown(req.N, req.Allow)
		if err != nil {
			return controlReply{Error: err.Error()}
		}
		// The answered request, for the confirmation.
		return controlReply{Approvals: []Approval{a}}
	case "otp-new":
		if err := h.RotatePassword(); err != nil {
			return controlReply{Error: err.Error()}
		}
		fallthrough
	case "otp":
		pw, mode := h.TempPassword()
		if pw == "" {
			return controlReply{Error: fmt.Sprintf("the host has no temporary password (password mode: %s)", mode)}
		}
		return controlReply{Password: pw}
	case "grants":
		// The grants file changed (revoke, reissue, suspend): apply it
		// to live sessions now rather than at the next tick.
		return controlReply{Closed: h.enforceGrants()}
	case "panic":
		return controlReply{Closed: h.endGrantSessions(req.All, reasonPanicPrefix+" (remohop host panic)")}
	case "sessions":
		out := []ControlSession{}
		for _, s := range h.Sessions() {
			peer := s.Auth.TokenName
			if peer == "" {
				peer = auth.Fingerprint(s.Auth.ClientKey)
			}
			cs := ControlSession{ID: s.ID(), Peer: peer, Device: s.Auth.ClientName, Identity: auth.Fingerprint(s.Auth.ClientKey),
				From: s.Remote.String(), Path: s.Path(), Since: s.Started}
			if cs.Authorizer = authorizerName(s.Auth.Scope); cs.Authorizer != "" {
				cs.Grant = s.Grant()
			}
			out = append(out, cs)
		}
		return controlReply{Sessions: out}
	case "disconnect":
		// N names the session; 0 ends them all.
		n := 0
		for _, s := range h.Sessions() {
			if req.N == 0 || s.ID() == req.N {
				if h.Disconnect(s.ID(), ReasonDisconnectedByOwner) == nil {
					n++
				}
			}
		}
		if req.N == 0 {
			// All of them: the clients a front end serves on this
			// host's ID too (front.go).
			n += h.endRelays(ReasonDisconnectedByOwner)
		}
		if req.N != 0 && n == 0 {
			return controlReply{Error: fmt.Sprintf("no session %d", req.N)}
		}
		return controlReply{Closed: n}
	}
	if fn, ok := controlOps.Load(req.Op); ok {
		res, err := fn.(ControlFunc)(h, req.Args)
		if err != nil {
			return controlReply{Error: err.Error()}
		}
		raw, err := json.Marshal(res)
		if err != nil {
			return controlReply{Error: err.Error()}
		}
		return controlReply{Result: raw}
	}
	return controlReply{Error: "unknown request"}
}

// errNotRunning is returned when no host answers on the control socket.
var errNotRunning = errors.New("no host is running here (start one with `remohop host`)")

// NotRunning reports whether err says no host answered on the control
// channel.
func NotRunning(err error) bool { return errors.Is(err, errNotRunning) }

// controlCall sends one request to the host running on dir.
func controlCall(dir string, req controlRequest) (*controlReply, error) {
	c, err := dialControl(dir)
	if err != nil {
		return nil, errNotRunning
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if err := json.NewEncoder(c).Encode(req); err != nil {
		return nil, err
	}
	var rep controlReply
	if err := json.NewDecoder(c).Decode(&rep); err != nil {
		return nil, fmt.Errorf("the running host did not answer: %w", err)
	}
	if rep.Error != "" {
		return nil, errors.New(rep.Error)
	}
	return &rep, nil
}

// LiveStatus asks the host running on dir for its current status. It
// returns (nil, nil) when none is running.
func LiveStatus(dir string) (*Status, error) {
	rep, err := controlCall(dir, controlRequest{Op: "status"})
	if errors.Is(err, errNotRunning) {
		// A host without a control socket still has its status file.
		return ReadStatus(dir)
	}
	if err != nil {
		return nil, err
	}
	return rep.Status, nil
}

// ControlSessions lists the sessions of the host running on dir.
func ControlSessions(dir string) ([]ControlSession, error) {
	rep, err := controlCall(dir, controlRequest{Op: "sessions"})
	if err != nil {
		return nil, err
	}
	return rep.Sessions, nil
}

// ControlDisconnect ends session id (0: every session) of the host running
// on dir and reports how many it ended.
func ControlDisconnect(dir string, id int) (int, error) {
	rep, err := controlCall(dir, controlRequest{Op: "disconnect", N: id})
	if err != nil {
		return 0, err
	}
	return rep.Closed, nil
}
