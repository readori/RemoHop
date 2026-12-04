package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/wire"
)

// restartHost is the host side of the test sessions' restart, pair and
// ping services: the real ones need a hostd session, and the restart must
// never restart anything here. A restart moves the host to a new boot
// (unless stuck), as a computer that restarted.
type restartHost struct {
	refuse       atomic.Value // string: the code to refuse with, "" to accept
	unattended   atomic.Bool
	temporary    atomic.Bool // the session logged in with the temporary password
	noPairing    atomic.Bool
	force        atomic.Bool
	stuck        atomic.Bool // a restart leaves the boot as it was
	outcome      atomic.Pointer[hostd.RestartOutcome]
	restarts     atomic.Int32
	pairs        atomic.Int32 // restart pairings
	lastingPairs atomic.Int32
	forced       atomic.Bool // the last restart request agreed to force
	boot         atomic.Value
	id           atomic.Value
}

func (rh *restartHost) services() *peer.Registry {
	rh.boot.Store("boot-1")
	rh.id.Store("")
	r := peer.HostServices.Wrapped(func(_ string, h peer.Handler) peer.Handler { return h })
	r.Handle(hostd.ServiceRestart, func(_ context.Context, _ *peer.Conn, s peer.Stream, raw json.RawMessage) error {
		var req struct {
			Op    string `json:"op"`
			Force bool   `json:"force"`
		}
		json.Unmarshal(raw, &req)
		if code, _ := rh.refuse.Load().(string); code != "" {
			return wire.WriteJSON(s, hostd.RestartInfo{Code: code, Error: "refused by the test host", Hint: hintOf(code)})
		}
		in := hostd.RestartInfo{Supported: true, Unattended: rh.unattended.Load(), Force: rh.force.Load(),
			Relogin: !rh.temporary.Load(), Boot: rh.boot.Load().(string)}
		in.Pairable = !in.Relogin && !rh.noPairing.Load()
		if req.Op == "pair" {
			// A restart pairing (hostd.PairForRestart).
			rh.pairs.Add(1)
			return wire.WriteJSON(s, hostd.Pairing{TokenID: "ab12", Token: testPairToken})
		}
		if req.Op == "restart" {
			rh.restarts.Add(1)
			rh.forced.Store(req.Force)
			in.OK, in.DelayMS, in.ID = true, 5000, fmt.Sprintf("restart-%d", rh.restarts.Load())
			rh.id.Store(in.ID)
			err := wire.WriteJSON(s, in)
			if !rh.stuck.Load() {
				rh.boot.Store("boot-2")
			}
			return err
		}
		return wire.WriteJSON(s, in)
	})
	r.Handle(hostd.ServicePair, func(_ context.Context, _ *peer.Conn, s peer.Stream, _ json.RawMessage) error {
		// The gateway must not make a lasting pairing for a restart.
		rh.lastingPairs.Add(1)
		return wire.WriteJSON(s, map[string]string{"error": "not in these tests"})
	})
	r.Handle(hostd.ServicePing, func(_ context.Context, _ *peer.Conn, s peer.Stream, _ json.RawMessage) error {
		info := hostd.PingInfo{Boot: rh.boot.Load().(string), Restart: rh.outcome.Load()}
		if err := wire.WriteJSON(s, info); err != nil {
			return err
		}
		var buf [8]byte
		for {
			if _, err := io.ReadFull(s, buf[:]); err != nil {
				return nil
			}
			if _, err := s.Write(buf[:]); err != nil {
				return err
			}
		}
	})
	return r
}

func hintOf(code string) string {
	if code == hostd.RestartNotPermitted {
		return hostd.HintPolkit
	}
	return ""
}

var testPairToken = bytes.Repeat([]byte{7}, auth.TokenSize)

// downDialer fails dials while the host is "down" (a count of attempts),
// and records when each dial came. After a restart of a host the session
// logged in to with its temporary password (newPassword), that password
// fails; the pairing the gateway made works.
type downDialer struct {
	*dialer
	down        atomic.Int32
	keyGone     atomic.Bool // the host came back with another identity
	newPassword atomic.Bool
	mu          sync.Mutex
	at          []time.Time
	reqs        []DialRequest
}

func (d *downDialer) dial(ctx context.Context, req DialRequest) (*peer.Conn, error) {
	d.mu.Lock()
	d.at = append(d.at, time.Now())
	d.reqs = append(d.reqs, DialRequest{Target: req.Target, Password: req.Password, Pairing: req.Pairing})
	d.mu.Unlock()
	if d.keyGone.Load() {
		return nil, fmt.Errorf("%w: the host presents another key", dial.ErrHostKeyChanged)
	}
	if d.down.Load() > 0 {
		d.down.Add(-1)
		return nil, errors.New("no answer from the host")
	}
	if req.Pairing != nil {
		if !bytes.Equal(req.Pairing.Token, testPairToken) {
			return nil, &auth.Error{Code: auth.CodeUnknownToken}
		}
		req.Pairing, req.Password = nil, "hostpw"
	} else if d.newPassword.Load() && req.Password == "hostpw" {
		return nil, &auth.Error{Code: auth.CodeAuthFailed}
	}
	return d.dialer.dial(ctx, req)
}

func (d *downDialer) lastReq() DialRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reqs[len(d.reqs)-1]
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
	return newRestartRigConfig(t, Config{Persistent: persistent, restartTiming: timing})
}

// newRestartRigConfig is newRestartRig with more of the gateway's Config.
func newRestartRigConfig(t *testing.T, cfg Config) *restartRig {
	t.Helper()
	testEnv(t)
	rh := &restartHost{}
	d := &downDialer{dialer: &dialer{t: t, services: rh.services()}}
	cfg.Dial = d.dial
	s := startServer(t, cfg)
	c := newLoopbackClient(t, s)
	c.newSession()
	key := c.connect("host.test:21118", "hostpw")
	return &restartRig{s: s, c: c, d: d, rh: rh, key: key}
}

func (r *restartRig) restart(t *testing.T) (int, restartView, *apiError) {
	t.Helper()
	return r.restartWith(t, false)
}

func (r *restartRig) restartWith(t *testing.T, force bool) (int, restartView, *apiError) {
	t.Helper()
	var j struct {
		restartView
		Error *apiError `json:"error"`
	}
	code := r.c.jsonCall("POST", "api/v1/restart", map[string]any{"c": r.key, "force": force}, &j)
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

// A host that never answers after its restart: restart_timeout for a
// service, restart_timeout_attended (someone must sign in) for a host that
// runs in a user's session.
func TestRestartTimeout(t *testing.T) {
	for _, unattended := range []bool{false, true} {
		want := "restart_timeout"
		if !unattended {
			want = "restart_timeout_attended"
		}
		t.Run(want, func(t *testing.T) { testRestartTimeout(t, unattended, want) })
	}
}

func testRestartTimeout(t *testing.T, unattended bool, want string) {
	timing := restartTiming{first: 100 * time.Millisecond, every: 100 * time.Millisecond, jitter: 10 * time.Millisecond, limit: 700 * time.Millisecond}
	r := newRestartRig(t, false, timing)
	r.rh.unattended.Store(unattended)
	r.d.down.Store(1 << 20) // never back
	asked := time.Now()
	if code, _, aerr := r.restart(t); code != http.StatusOK {
		t.Fatalf("restart: %d %v", code, aerr)
	}
	v := r.waitView(t, "failed", func(ci connInfo) bool { return ci.State == stateFailed })
	if v.Error == nil || v.Error.Code != want {
		t.Fatalf("after the limit: %+v", v)
	}
	if !unattended && !strings.Contains(v.Error.Message, "signs in") {
		t.Fatalf("message %q does not say someone must sign in", v.Error.Message)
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
		if code != tc.status || aerr == nil || aerr.Code != restartCode(tc.code, hintOf(tc.code)) {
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
	if code := r.c.jsonCall("GET", "api/v1/restart?c="+r.key, nil, &v); code != 200 || v.Supported || v.Code != "restart_not_permitted_polkit" {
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
		r.rh.unattended.Store(true)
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

// A session logged in with the host's temporary password: the host makes a
// new one when it starts. The gateway pairs first (in memory) and logs in
// with the pairing after the restart; the password goes.
func TestRestartPairsForTemporaryPassword(t *testing.T) {
	r := newRestartRig(t, false, quickRestart)
	r.rh.temporary.Store(true)
	var v restartView
	if code := r.c.jsonCall("GET", "api/v1/restart?c="+r.key, nil, &v); code != 200 || !v.Relogin {
		t.Fatalf("info: %d %+v", code, v)
	}
	code, rv, aerr := r.restart(t)
	if code != http.StatusOK || !rv.Relogin {
		t.Fatalf("restart: %d %+v %v", code, rv, aerr)
	}
	r.d.newPassword.Store(true)
	if r.rh.pairs.Load() != 1 || r.rh.lastingPairs.Load() != 0 {
		t.Fatalf("%d restart pairings and %d lasting ones before the restart, want 1 and 0", r.rh.pairs.Load(), r.rh.lastingPairs.Load())
	}
	if r.pooledOf(t).kept.holdsPassword() {
		t.Fatal("the temporary password is still kept beside the pairing")
	}
	r.waitView(t, "connected", func(ci connInfo) bool { return ci.State == stateConnected })
	if last := r.d.lastReq(); last.Pairing == nil || last.Password != "" {
		t.Fatalf("the login after the restart was %+v, want the pairing", last)
	}
}

// Without pairing, the temporary password is all the session has: the
// dialog is told (relogin false), and the wait ends plainly when the host
// answers with its new password, not as a bad password.
func TestRestartNoRelogin(t *testing.T) {
	r := newRestartRig(t, false, quickRestart)
	r.rh.temporary.Store(true)
	r.rh.noPairing.Store(true)
	var v restartView
	if code := r.c.jsonCall("GET", "api/v1/restart?c="+r.key, nil, &v); code != 200 || v.Relogin || !v.Supported {
		t.Fatalf("info: %d %+v", code, v)
	}
	if code, rv, aerr := r.restart(t); code != http.StatusOK || rv.Relogin {
		t.Fatalf("restart: %d %+v %v", code, rv, aerr)
	}
	r.d.newPassword.Store(true)
	ci := r.waitView(t, "failed", func(ci connInfo) bool { return ci.State == stateFailed })
	if ci.Error == nil || ci.Error.Code != "restart_no_relogin" {
		t.Fatalf("after the host came back with a new password: %+v", ci)
	}
}

// A host that answers on the same boot has not restarted: the session
// keeps waiting (and gives up at the limit, not "back"); a failure the
// host reports for this restart ends the wait at once, with its reason.
func TestRestartSameBoot(t *testing.T) {
	timing := restartTiming{first: 100 * time.Millisecond, every: 100 * time.Millisecond, jitter: 10 * time.Millisecond, limit: 900 * time.Millisecond}
	r := newRestartRig(t, false, timing)
	r.rh.stuck.Store(true)
	if code, _, aerr := r.restart(t); code != http.StatusOK {
		t.Fatalf("restart: %d %v", code, aerr)
	}
	for end := time.Now().Add(5 * time.Second); len(r.d.dials()) < 3 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if ci, _ := r.view(t); ci.State == stateConnected || ci.State == stateFailed {
		t.Fatalf("a login to the same boot counted as back: %+v", ci)
	}
	ci := r.waitView(t, "failed", func(ci connInfo) bool { return ci.State == stateFailed })
	if ci.Error == nil || ci.Error.Code != "restart_timeout" {
		t.Fatalf("same boot until the limit: %+v", ci)
	}

	r = newRestartRig(t, false, quickRestart)
	r.rh.stuck.Store(true)
	start := time.Now()
	if code, _, aerr := r.restart(t); code != http.StatusOK {
		t.Fatalf("restart: %d %v", code, aerr)
	}
	r.rh.outcome.Store(&hostd.RestartOutcome{ID: r.rh.id.Load().(string), Code: hostd.RestartNotPermitted, Hint: hostd.HintPolkit, Error: "polkit says no"})
	ci = r.waitView(t, "failed", func(ci connInfo) bool { return ci.State == stateFailed })
	if ci.Error == nil || ci.Error.Code != "restart_not_permitted_polkit" || !contains(ci.Error.Message, "polkit says no") {
		t.Fatalf("a restart the host reports failed: %+v", ci)
	}
	if took := time.Since(start); took > quickRestart.limit/2 {
		t.Fatalf("a failed restart was waited for %v", took)
	}
}

// A forced restart (a locked Windows session) goes only with the user's
// consent, which the page sends.
func TestRestartForceConsent(t *testing.T) {
	r := newRestartRig(t, false, quickRestart)
	r.rh.force.Store(true)
	var v restartView
	if code := r.c.jsonCall("GET", "api/v1/restart?c="+r.key, nil, &v); code != 200 || !v.Force {
		t.Fatalf("info: %d %+v", code, v)
	}
	if code, rv, aerr := r.restartWith(t, true); code != http.StatusOK || !rv.Force || !r.rh.forced.Load() {
		t.Fatalf("restart with consent: %d %+v %v (forced %v)", code, rv, aerr, r.rh.forced.Load())
	}
}

// savedPasswords is a stand-in for the gateway's saved passwords.
type savedPasswords struct {
	mu sync.Mutex
	m  map[string]string
}

func (sp *savedPasswords) save(target, pw string) error {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if pw == "" {
		delete(sp.m, target)
	} else {
		sp.m[target] = pw
	}
	return nil
}

func (sp *savedPasswords) get(target string) (string, error) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.m[target], nil
}

// A password this device saved for a host that does not pair ("remember
// this computer") is the temporary one: when the host comes back from a
// restart with a new one, it goes, so that the host list no longer says no
// password is needed. One that still works stays.
func TestRestartNoReloginForgetsSavedPassword(t *testing.T) {
	sp := &savedPasswords{m: map[string]string{"host.test:21118": "hostpw"}}
	r := newRestartRigConfig(t, Config{restartTiming: quickRestart, SavePassword: sp.save, Password: sp.get})
	r.rh.temporary.Store(true)
	r.rh.noPairing.Store(true)
	if code, _, aerr := r.restart(t); code != http.StatusOK {
		t.Fatalf("restart: %d %v", code, aerr)
	}
	r.d.newPassword.Store(true)
	ci := r.waitView(t, "failed", func(ci connInfo) bool { return ci.State == stateFailed })
	if ci.Error == nil || ci.Error.Code != "restart_no_relogin" {
		t.Fatalf("after the host came back with a new password: %+v", ci)
	}
	if pw, _ := sp.get("host.test:21118"); pw != "" {
		t.Fatal("the stale saved password is still saved")
	}

	// A host whose login lasts: back, and the saved password stays.
	sp2 := &savedPasswords{m: map[string]string{"host.test:21118": "hostpw"}}
	r = newRestartRigConfig(t, Config{restartTiming: quickRestart, SavePassword: sp2.save, Password: sp2.get})
	if code, _, aerr := r.restart(t); code != http.StatusOK {
		t.Fatalf("restart: %d %v", code, aerr)
	}
	r.waitView(t, "connected", func(ci connInfo) bool { return ci.State == stateConnected })
	if pw, _ := sp2.get("host.test:21118"); pw != "hostpw" {
		t.Fatal("a saved password that still works was removed")
	}
}
