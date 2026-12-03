package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/wire"
)

// restartHost is the host side of the test sessions' restart service: the
// real one needs a hostd session, and must never restart anything here.
type restartHost struct {
	refuse     atomic.Value // string: the code to refuse with, "" to accept
	unattended atomic.Bool
	restarts   atomic.Int32
}

func (rh *restartHost) services() *peer.Registry {
	r := peer.HostServices.Wrapped(func(_ string, h peer.Handler) peer.Handler { return h })
	r.Handle(hostd.ServiceRestart, func(_ context.Context, _ *peer.Conn, s peer.Stream, raw json.RawMessage) error {
		var req struct {
			Op string `json:"op"`
		}
		json.Unmarshal(raw, &req)
		if code, _ := rh.refuse.Load().(string); code != "" {
			return wire.WriteJSON(s, hostd.RestartInfo{Code: code, Error: "refused by the test host"})
		}
		in := hostd.RestartInfo{Supported: true, Unattended: rh.unattended.Load()}
		if req.Op == "restart" {
			rh.restarts.Add(1)
			in.OK, in.DelayMS = true, 5000
		}
		return wire.WriteJSON(s, in)
	})
	return r
}

// downDialer fails dials while the host is "down" (a count of attempts),
// and records when each dial came.
type downDialer struct {
	*dialer
	down    atomic.Int32
	keyGone atomic.Bool // the host came back with another identity
	mu      sync.Mutex
	at      []time.Time
}

func (d *downDialer) dial(ctx context.Context, req DialRequest) (*peer.Conn, error) {
	d.mu.Lock()
	d.at = append(d.at, time.Now())
	d.mu.Unlock()
	if d.keyGone.Load() {
		return nil, fmt.Errorf("%w: the host presents another key", dial.ErrHostKeyChanged)
	}
	if d.down.Load() > 0 {
		d.down.Add(-1)
		return nil, errors.New("no answer from the host")
	}
	return d.dialer.dial(ctx, req)
}

func (d *downDialer) dials() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]time.Time(nil), d.at...)
}

type restartRig struct {
	s   *Server
	c   *client
	d   *downDialer
	rh  *restartHost
	key string
}

var quickRestart = restartTiming{first: 400 * time.Millisecond, every: 150 * time.Millisecond, jitter: 50 * time.Millisecond, limit: 10 * time.Second}

func newRestartRig(t *testing.T, persistent bool, timing restartTiming) *restartRig {
	t.Helper()
	testEnv(t)
	rh := &restartHost{}
	d := &downDialer{dialer: &dialer{t: t, services: rh.services()}}
	s := startServer(t, Config{Dial: d.dial, Persistent: persistent, restartTiming: timing})
	c := newLoopbackClient(t, s)
	c.newSession()
	key := c.connect("host.test:21118", "hostpw")
	return &restartRig{s: s, c: c, d: d, rh: rh, key: key}
}

func (r *restartRig) restart(t *testing.T) (int, restartView, *apiError) {
	t.Helper()
	var j struct {
		restartView
		Error *apiError `json:"error"`
	}
	code := r.c.jsonCall("POST", "api/v1/restart", map[string]any{"c": r.key}, &j)
	return code, j.restartView, j.Error
}

func (r *restartRig) view(t *testing.T) (connInfo, bool) {
	t.Helper()
	var j struct {
		Conns []connInfo `json:"conns"`
	}
	r.c.jsonCall("GET", "api/v1/connections", nil, &j)
	for _, ci := range j.Conns {
		if ci.Key == r.key {
			return ci, true
		}
	}
	return connInfo{}, false
}

// waitView waits until the session's view satisfies ok.
func (r *restartRig) waitView(t *testing.T, what string, ok func(connInfo) bool) connInfo {
	t.Helper()
	var last connInfo
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		v, listed := r.view(t)
		if listed && ok(v) {
			return v
		}
		last = v
	}
	t.Fatalf("the session never became %s: %+v", what, last)
	return connInfo{}
}

// The desktop app's gateway is not persistent: a session that asked for a
// restart still comes back, with the password typed for it, on the longer
// schedule; it is listed as restarting meanwhile.
func TestRestartComesBack(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		t.Run(fmt.Sprintf("persistent=%v", persistent), func(t *testing.T) {
			r := newRestartRig(t, persistent, quickRestart)
			before := len(r.d.dials())
			r.d.down.Store(2) // the first two logins find the host down
			asked := time.Now()
			code, v, aerr := r.restart(t)
			if code != http.StatusOK || !v.OK || v.DelayMS != 5000 || aerr != nil {
				t.Fatalf("restart: %d %+v %v", code, v, aerr)
			}
			if r.rh.restarts.Load() != 1 {
				t.Fatalf("the host was asked %d times", r.rh.restarts.Load())
			}
			ci, listed := r.view(t)
			if !listed || ci.State != stateRestarting {
				t.Fatalf("after the request: listed %v, %+v", listed, ci)
			}
			// The tabs are told to wait, not that the session is gone.
			code, body := r.c.do("GET", "api/v1/info?c="+r.key, nil, nil)
			if code != http.StatusServiceUnavailable || !contains(string(body), `"restarting"`) {
				t.Fatalf("info while restarting: %d %s", code, body)
			}
			// The app coming to the foreground does not hurry the first
			// login: the host may still be going down.
			r.s.ReconnectNow()
			time.Sleep(quickRestart.first / 2)
			if n := len(r.d.dials()); n != before {
				t.Fatalf("%d logins before the first was due", n-before)
			}
			r.waitView(t, "connected", func(ci connInfo) bool { return ci.State == stateConnected })
			at := r.d.dials()[before:]
			if len(at) != 3 {
				t.Fatalf("%d logins, want 3 (two while the host was down)", len(at))
			}
			if first := at[0].Sub(asked); first < quickRestart.first {
				t.Fatalf("first login %v after the request, want at least %v", first, quickRestart.first)
			}
			for i := 1; i < len(at); i++ {
				if gap := at[i].Sub(at[i-1]); gap < quickRestart.every {
					t.Fatalf("login %d came %v after the one before, want at least %v", i, gap, quickRestart.every)
				}
			}
			// The same credential: the password typed for the session.
			r.d.dialer.mu.Lock()
			last := r.d.dialer.calls[len(r.d.dialer.calls)-1]
			r.d.dialer.mu.Unlock()
			if last.Password != "hostpw" || last.Target != "host.test:21118" {
				t.Fatalf("the login after the restart was %+v", last)
			}
			var info map[string]any
			if code := r.c.jsonCall("GET", "api/v1/info?c="+r.key, nil, &info); code != 200 {
				t.Fatalf("info after the restart: %d %v", code, info)
			}
			if ci, _ := r.view(t); ci.RestartElapsed != 0 || ci.Reconnects != 1 {
				t.Fatalf("after coming back: %+v", ci)
			}
		})
	}
}

func TestRestartTimeout(t *testing.T) {
	timing := restartTiming{first: 100 * time.Millisecond, every: 100 * time.Millisecond, jitter: 10 * time.Millisecond, limit: 700 * time.Millisecond}
	r := newRestartRig(t, false, timing)
	r.d.down.Store(1 << 20) // never back
	asked := time.Now()
	if code, _, aerr := r.restart(t); code != http.StatusOK {
		t.Fatalf("restart: %d %v", code, aerr)
	}
	v := r.waitView(t, "failed", func(ci connInfo) bool { return ci.State == stateFailed })
	if v.Error == nil || v.Error.Code != "restart_timeout" {
		t.Fatalf("after the limit: %+v", v)
	}
	if took := time.Since(asked); took < timing.limit {
		t.Fatalf("gave up after %v, before the %v limit", took, timing.limit)
	}
	n := len(r.d.dials())
	time.Sleep(300 * time.Millisecond)
	if len(r.d.dials()) != n {
		t.Fatal("still logging in after giving up")
	}
	// The failure stays listed, and says so to the tabs.
	code, body := r.c.do("GET", "api/v1/info?c="+r.key, nil, nil)
	if code != http.StatusGone {
		t.Fatalf("info after the timeout: %d %s", code, body)
	}
	// Disconnect clears it.
	r.c.jsonCall("POST", "api/v1/disconnect", map[string]any{"c": r.key}, nil)
	if _, listed := r.view(t); listed {
		t.Fatal("still listed after Disconnect")
	}
}

// A host that comes back with another identity is the usual
// host_key_changed failure, never accepted.
func TestRestartHostKeyChanged(t *testing.T) {
	r := newRestartRig(t, true, quickRestart)
	r.d.keyGone.Store(true)
	if code, _, aerr := r.restart(t); code != http.StatusOK {
		t.Fatalf("restart: %d %v", code, aerr)
	}
	v := r.waitView(t, "failed", func(ci connInfo) bool { return ci.State == stateFailed })
	if v.Error == nil || v.Error.Code != "host_key_changed" {
		t.Fatalf("after the host came back as another: %+v", v)
	}
	n := len(r.d.dials())
	time.Sleep(400 * time.Millisecond)
	if len(r.d.dials()) != n {
		t.Fatal("kept logging in to a host whose key changed")
	}
}

func TestRestartRefused(t *testing.T) {
	r := newRestartRig(t, false, quickRestart)
	for _, tc := range []struct {
		code   string
		status int
	}{
		{hostd.RestartNoControl, http.StatusForbidden},
		{hostd.RestartNotPermitted, http.StatusForbidden},
		{hostd.RestartBusy, http.StatusConflict},
	} {
		r.rh.refuse.Store(tc.code)
		code, _, aerr := r.restart(t)
		if code != tc.status || aerr == nil || aerr.Code != "restart_"+tc.code {
			t.Fatalf("refused with %s: %d %+v", tc.code, code, aerr)
		}
	}
	if ci, _ := r.view(t); ci.State != stateConnected {
		t.Fatalf("a refused restart changed the session: %+v", ci)
	}
	if len(r.d.dials()) != 1 {
		t.Fatal("a refused restart logged in again")
	}
}

func TestRestartInfo(t *testing.T) {
	r := newRestartRig(t, false, quickRestart)
	for _, unattended := range []bool{false, true} {
		r.rh.unattended.Store(unattended)
		var v restartView
		if code := r.c.jsonCall("GET", "api/v1/restart?c="+r.key, nil, &v); code != 200 || !v.Supported || v.Unattended != unattended {
			t.Fatalf("info (unattended %v): %d %+v", unattended, code, v)
		}
	}
	r.rh.refuse.Store(hostd.RestartNotPermitted)
	var v restartView
	if code := r.c.jsonCall("GET", "api/v1/restart?c="+r.key, nil, &v); code != 200 || v.Supported || v.Code != "restart_not_permitted" {
		t.Fatalf("info from a host that may not restart: %d %+v", code, v)
	}
	r.rh.refuse.Store(hostd.RestartNoControl)
	var j struct {
		Error *apiError `json:"error"`
	}
	if code := r.c.jsonCall("GET", "api/v1/restart?c="+r.key, nil, &j); code != http.StatusForbidden || j.Error == nil || j.Error.Code != "restart_no_control" {
		t.Fatalf("info without control: %d %+v", code, j.Error)
	}
}

// pooledOf is the gateway's session behind key.
func (r *restartRig) pooledOf(t *testing.T) *pooled {
	t.Helper()
	for _, p := range r.s.allPooled() {
		if p.key == r.key {
			return p
		}
	}
	t.Fatalf("no session %s", r.key)
	return nil
}

// The password typed for a session stays in the gateway's memory only
// while the session can still use it: it goes when the user ends the
// session, and when the wait after a restart gives up. It never reaches
// the page.
func TestKeptPasswordForgotten(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		t.Run(fmt.Sprintf("disconnect/persistent=%v", persistent), func(t *testing.T) {
			r := newRestartRig(t, persistent, quickRestart)
			p := r.pooledOf(t)
			if p.kept == nil || !p.kept.holdsPassword() {
				t.Fatal("a live session keeps no way to log in again with its password")
			}
			code, body := r.c.do("GET", "api/v1/connections", nil, nil)
			if code != 200 || contains(string(body), "hostpw") {
				t.Fatalf("connections: %d, the password in the page's list: %v", code, contains(string(body), "hostpw"))
			}
			r.c.jsonCall("POST", "api/v1/disconnect", map[string]any{"c": r.key}, nil)
			if p.kept.holdsPassword() {
				t.Fatal("the password is still kept after Disconnect")
			}
			if _, err := p.kept.redial(context.Background(), nil); !errors.Is(err, errLoginForgotten) {
				t.Fatalf("a forgotten login dialled: %v", err)
			}
		})
	}
	t.Run("restart timeout", func(t *testing.T) {
		timing := restartTiming{first: 100 * time.Millisecond, every: 100 * time.Millisecond, jitter: 10 * time.Millisecond, limit: 500 * time.Millisecond}
		r := newRestartRig(t, false, timing)
		p := r.pooledOf(t)
		r.d.down.Store(1 << 20)
		if code, _, aerr := r.restart(t); code != http.StatusOK {
			t.Fatalf("restart: %d %v", code, aerr)
		}
		v := r.waitView(t, "failed", func(ci connInfo) bool { return ci.State == stateFailed })
		if v.Error == nil || v.Error.Code != "restart_timeout" {
			t.Fatalf("after the limit: %+v", v)
		}
		// Still listed (the user has not closed it), but its password is gone.
		if p.kept.holdsPassword() {
			t.Fatal("the password is still kept after the restart wait gave up")
		}
		code, body := r.c.do("GET", "api/v1/connections", nil, nil)
		if code != 200 || contains(string(body), "hostpw") {
			t.Fatalf("connections after the timeout: %d", code)
		}
	})
}
