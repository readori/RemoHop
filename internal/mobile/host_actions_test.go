package mobile

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/svc/desktop"
	"github.com/readori/RemoHop/internal/svc/input"
	"github.com/readori/RemoHop/internal/svc/screenshot"
)

// The command line's single actions get a clear answer from a phone,
// not "unknown service" (readori/RemoHop#310).
func TestPhoneSingleActions(t *testing.T) {
	if inputService != input.ServiceName {
		t.Fatalf("inputService = %q, want %q", inputService, input.ServiceName)
	}
	client, _ := peertest.PairWith(t, phoneServices(desktop.NewScreen(desktop.ScreenConfig{})))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	check := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "only in a remote desktop session") {
			t.Fatalf("%s: err = %v, want the phone's explanation", what, err)
		}
	}
	_, err := input.Click(ctx, client, 10, 10, input.ClickOptions{})
	check("click", err)
	_, err = input.Key(ctx, client, []string{"Enter"}, input.KeyOptions{})
	check("press", err)
	_, err = input.Type(ctx, client, "hi", input.TypeOptions{})
	check("type", err)
	_, err = screenshot.Capture(ctx, client, screenshot.Options{})
	check("screenshot", err)
}
