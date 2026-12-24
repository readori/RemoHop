package input

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/svc/screenshot"
	"github.com/readori/RemoHop/internal/wire"
)

// TestHostTextIsCleaned: the words a host puts into its answer are printed
// by the command, so none of them reaches the terminal with control
// characters in it. The action and the button did (audit, 2026-12).
func TestHostTextIsCleaned(t *testing.T) {
	const esc = "\x1b]0;owned\x07\x1b[2J"
	answers := []*Result{
		{Action: opClick, Button: "left" + esc},
		{Action: "moved" + esc},
		{Action: opKey, Keys: []string{"ctrl+c" + esc}},
		{Action: opMove, Warning: "careful" + esc, Display: screenshot.Display{Index: 1, Name: "HDMI" + esc}},
	}
	var n int
	reg := peer.NewRegistry()
	reg.Handle(ServiceName, func(ctx context.Context, c *peer.Conn, s peer.Stream, req json.RawMessage) error {
		r := answers[n%len(answers)]
		n++
		return wire.WriteJSON(s, reply{Result: r})
	})
	client, _ := peertest.PairWith(t, reg)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for range answers {
		res, err := Move(ctx, client, 1, 1, MoveOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if out := describe(res) + res.Warning; strings.ContainsAny(out, "\x1b\x07") {
			t.Errorf("control characters of the host in what is printed: %q", out)
		}
	}
}
