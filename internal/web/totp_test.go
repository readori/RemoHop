package web

import (
	"context"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/dial"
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

	// A wrong code ends the attempt with totp_failed.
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
