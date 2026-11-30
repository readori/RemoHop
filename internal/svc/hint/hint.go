// Package hint lets a viewer send a short one-line text hint to the person at
// the host (a phone's owner), shown by the host app.
//
// Protocol: the client opens the "hint" service with {"text": "..."}; the
// host replies with one JSON object, {"ok":true} or {"error": code}, and
// closes the stream. Codes: "hints_off", "empty", "too_long", "too_fast".
//
// Security: the text comes from an untrusted peer, so the host strips control
// characters, trims it, bounds it to MaxRunes and accepts at most one hint per
// MinInterval per connection. The service belongs to the "screen" feature.
package hint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/wire"
)

// ServiceName is the peer service for hints.
const ServiceName = "hint"

const (
	// MaxRunes bounds a hint's length in characters.
	MaxRunes = 120
	// MinInterval is the shortest time between two hints of one connection.
	MinInterval = 3 * time.Second
)

// Errors Send returns for the host's refusals.
var (
	ErrTooFast = errors.New("hint: too fast, wait a few seconds")
	ErrOff     = errors.New("hint: the host has hints turned off")
	ErrTooLong = errors.New("hint: text is too long")
	ErrEmpty   = errors.New("hint: text is empty")
)

func init() { perm.Register(ServiceName, perm.Screen) }

var now = time.Now

type request struct {
	Text string `json:"text"`
}

type reply struct {
	OK    bool   `json:"ok,omitempty"`
	Error string `json:"error,omitempty"`
}

const maxTracked = 1024

var (
	limMu sync.Mutex
	last  = map[*peer.Conn]time.Time{}
)

// allow records a hint from c and reports whether it is not too soon. The
// record goes when c ends, so that the map does not keep ended connections.
func allow(c *peer.Conn) bool {
	t := now()
	limMu.Lock()
	defer limMu.Unlock()
	p, ok := last[c]
	if ok && t.Sub(p) < MinInterval {
		return false
	}
	if !ok && c != nil {
		context.AfterFunc(c.Context(), func() {
			limMu.Lock()
			delete(last, c)
			limMu.Unlock()
		})
	}
	if len(last) >= maxTracked {
		for k, v := range last {
			if t.Sub(v) >= MinInterval {
				delete(last, k)
			}
		}
		if len(last) >= maxTracked {
			clear(last)
		}
	}
	last[c] = t
	return true
}

// Handler serves the hint service. enabled says whether hints are on; deliver
// shows a cleaned hint from c and may return ErrOff when nobody can show it.
func Handler(deliver func(c *peer.Conn, text string) error, enabled func() bool) peer.Handler {
	return func(ctx context.Context, c *peer.Conn, s peer.Stream, req json.RawMessage) error {
		defer s.Close()
		return wire.WriteJSON(s, handle(c, req, deliver, enabled))
	}
}

func handle(c *peer.Conn, raw json.RawMessage, deliver func(*peer.Conn, string) error, enabled func() bool) reply {
	if !enabled() {
		return reply{Error: "hints_off"}
	}
	var r request
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &r); err != nil {
			return reply{Error: "bad_request"}
		}
	}
	text := strings.TrimSpace(cli.Sanitize(auth.CleanText(r.Text, 8*MaxRunes)))
	switch {
	case text == "":
		return reply{Error: "empty"}
	case utf8.RuneCountInString(text) > MaxRunes:
		return reply{Error: "too_long"}
	case !allow(c):
		return reply{Error: "too_fast"}
	}
	if err := deliver(c, text); err != nil {
		if errors.Is(err, ErrOff) {
			return reply{Error: "hints_off"}
		}
		return reply{Error: "failed"}
	}
	return reply{OK: true}
}

// Send sends a hint to the host on c.
func Send(ctx context.Context, c *peer.Conn, text string) error {
	s, err := c.Open(ctx, ServiceName, request{Text: text})
	if err != nil {
		return err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, s.Reset)
	defer stop()
	var rep reply
	if err := wire.ReadJSON(s, &rep); err != nil {
		if ce := ctx.Err(); ce != nil {
			return ce
		}
		return fmt.Errorf("hint: %w", err)
	}
	switch {
	case rep.OK:
		return nil
	case rep.Error == "too_fast":
		return ErrTooFast
	case rep.Error == "hints_off":
		return ErrOff
	case rep.Error == "too_long":
		return ErrTooLong
	case rep.Error == "empty":
		return ErrEmpty
	}
	return fmt.Errorf("hint: host: %s", cli.Sanitize(rep.Error))
}
