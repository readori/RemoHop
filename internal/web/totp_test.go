package web

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
)

// totpDialer stands in for a host with the two-step check: after the
// password it asks the dial's prompt (the page) for a code, and wants
// "123456".
func totpDialer(d *dialer) DialFunc {
	return func(ctx context.Context, req DialRequest) (*peer.Conn, error) {
		prompt := dial.TOTPPromptFrom(ctx)
		if prompt == nil {
			return nil, &auth.Error{Code: auth.CodeTOTPRequired}
		}
		code, err := prompt(ctx, dial.TOTPRequest{Target: req.Target, Attempt: 1})
		if err != nil {
			return nil, err
		}
		if code == "" {
			return nil, &auth.Error{Code: auth.CodeTOTPRequired}
		}
		if code != "123456" {
			return nil, &auth.Error{Code: auth.CodeTOTPFailed}
		}
		return d.dial(ctx, req)
	}
}

// waitAttempt polls attempt id until it is in one of states.
func (c *client) waitAttempt(id string, states ...string) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var j map[string]any
		c.jsonCall("GET", "api/v1/connect/"+id, nil, &j)
		for _, s := range states {
			if j["state"] == s {
				return j
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.t.Fatalf("attempt %s never reached %v", id, states)
	return nil
}

func (c *client) startConnect(target, password string) string {
	c.t.Helper()
	var a map[string]any
	if code := c.jsonCall("POST", "api/v1/connect", map[string]any{"target": target, "password": password}, &a); code != 202 {
		c.t.Fatalf("connect: %d %v", code, a)
	}
	return a["attempt"].(string)
}

func TestConnectTOTP(t *testing.T) {
	testEnv(t)
	d := &dialer{t: t}
	s := startServer(t, Config{Dial: totpDialer(d)})
	c := newLoopbackClient(t, s)
	c.newSession()

	// The page is asked, and its code goes through.
	id := c.startConnect("123456789", "hostpw")
	j := c.waitAttempt(id, "totp_required")
	if ask, _ := j["totp"].(map[string]any); ask == nil || ask["n"] != float64(1) {
		t.Fatalf("attempt while asking: %v", j)
	}
	var e struct{ Error apiError }
	if code := c.jsonCall("POST", "api/v1/connect/"+id+"/totp", map[string]any{"code": "12ab56"}, &e); code != 400 || e.Error.Code != "bad_code" {
		t.Fatalf("malformed code: %d %+v", code, e)
	}
	if code := c.jsonCall("POST", "api/v1/connect/"+id+"/totp", map[string]any{"code": "123 456"}, nil); code != 200 {
		t.Fatalf("code: %d", code)
	}
	j = c.waitAttempt(id, "connected", "failed")
	if j["state"] != "connected" || j["totp"] != nil {
		t.Fatalf("after the code: %v", j)
	}
	// Not waiting any more.
	if code := c.jsonCall("POST", "api/v1/connect/"+id+"/totp", map[string]any{"code": "123456"}, &e); code != 409 || e.Error.Code != "not_waiting" {
		t.Fatalf("code for a finished attempt: %d %+v", code, e)
	}
	// The code never reaches the notices.
	for _, ws := range s.sessions {
		for _, a := range ws.attempts {
			for _, n := range a.snapshot()["notices"].([]string) {
				if n == "123456" {
					t.Fatal("code in the notices")
				}
			}
		}
	}

	// A dial that does not ask again (this stand-in; the real dial asks for
	// up to three codes, see TestConnectTOTPRealHost) ends the attempt
	// with totp_failed.
	id = c.startConnect("987654321", "hostpw")
	c.waitAttempt(id, "totp_required")
	c.jsonCall("POST", "api/v1/connect/"+id+"/totp", map[string]any{"code": "654321"}, nil)
	j = c.waitAttempt(id, "failed")
	if err, _ := j["error"].(map[string]any); err == nil || err["code"] != "totp_failed" {
		t.Fatalf("wrong code: %v", j)
	}

	// Cancelling while asked ends the wait.
	id = c.startConnect("111222333", "hostpw")
	c.waitAttempt(id, "totp_required")
	c.jsonCall("DELETE", "api/v1/connect/"+id, nil, nil)
	c.waitAttempt(id, "canceled")
}

// totpHost runs a real host with the two-step check on and returns it with
// its secret.
func totpHost(t *testing.T) (*hostd.Host, []byte) {
	t.Helper()
	dir := t.TempDir()
	secret, err := auth.NewTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.OpenTOTPStore(dir).Enable(secret); err != nil {
		t.Fatal(err)
	}
	h, err := hostd.New(hostd.Config{Dir: dir, Listen: "127.0.0.1:0", Locals: func() []netip.Addr { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return h, secret
}

// Against a real host and the real dial: a wrong code is asked again (the
// page is told the last one was wrong), the right one gets in; cancelling
// while asked is not a failed guess; and the time spent typing does not
// count against the connect's time budget.
func TestConnectTOTPRealHost(t *testing.T) {
	testEnv(t)
	h, secret := totpHost(t)
	s := startServer(t, Config{ConfigDir: t.TempDir(), DialTimeout: 20 * time.Second})
	c := newLoopbackClient(t, s)
	c.newSession()
	target := h.Addr().String()
	code := func() string { return auth.TOTPCode(secret, time.Now()) }
	wrong := func() string {
		for _, w := range []string{"000000", "111111", "222222"} {
			if _, ok := auth.TOTPMatch(secret, w, time.Now()); !ok {
				return w
			}
		}
		return "333333"
	}

	// Cancelled while asked, five times: not counted, so no lockout.
	for i := 0; i < 5; i++ {
		id := c.startConnect(target, h.Password())
		c.waitAttempt(id, "totp_required")
		c.jsonCall("DELETE", "api/v1/connect/"+id, nil, nil)
		c.waitAttempt(id, "canceled")
	}

	id := c.startConnect(target, h.Password())
	j := c.waitAttempt(id, "totp_required")
	if ask, _ := j["totp"].(map[string]any); ask == nil || ask["n"] != float64(1) || ask["retry"] == true {
		t.Fatalf("first ask: %v", j)
	}
	c.jsonCall("POST", "api/v1/connect/"+id+"/totp", map[string]any{"code": wrong()}, nil)
	// Asked again, as the second code, saying the first was wrong.
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		c.jsonCall("GET", "api/v1/connect/"+id, nil, &j)
		if ask, _ := j["totp"].(map[string]any); ask != nil && ask["n"] == float64(2) {
			if ask["retry"] != true {
				t.Fatalf("second ask does not say the first code was wrong: %v", j)
			}
			break
		}
		if j["state"] == "failed" || time.Now().After(end) {
			t.Fatalf("after a wrong code: %v", j)
		}
	}
	if code := c.jsonCall("POST", "api/v1/connect/"+id+"/totp", map[string]any{"code": code()}, nil); code != 200 {
		t.Fatalf("second code: %d", code)
	}
	if j = c.waitAttempt(id, "connected", "failed"); j["state"] != "connected" {
		t.Fatalf("with the right code: %v", j)
	}
}

// The time the person takes to type a code does not count against the
// connect's time budget.
func TestConnectTOTPPausesBudget(t *testing.T) {
	testEnv(t)
	d := &dialer{t: t}
	s := startServer(t, Config{Dial: totpDialer(d), DialTimeout: 400 * time.Millisecond})
	c := newLoopbackClient(t, s)
	c.newSession()
	id := c.startConnect("123456789", "hostpw")
	c.waitAttempt(id, "totp_required")
	time.Sleep(time.Second) // longer than the whole budget
	if code := c.jsonCall("POST", "api/v1/connect/"+id+"/totp", map[string]any{"code": "123456"}, nil); code != 200 {
		t.Fatalf("code after a slow typist: %d", code)
	}
	if j := c.waitAttempt(id, "connected", "failed"); j["state"] != "connected" {
		t.Fatalf("after a slow typist: %v", j)
	}
	// Without a code the budget still ends a dial that hangs.
	slow := startServer(t, Config{Dial: func(ctx context.Context, req DialRequest) (*peer.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}, DialTimeout: 200 * time.Millisecond})
	c2 := newLoopbackClient(t, slow)
	c2.newSession()
	id = c2.startConnect("123456789", "hostpw")
	j := c2.waitAttempt(id, "failed", "canceled")
	if e, _ := j["error"].(map[string]any); j["state"] != "failed" || e["code"] != "timeout" {
		t.Fatalf("a hanging dial: %v", j)
	}
}
