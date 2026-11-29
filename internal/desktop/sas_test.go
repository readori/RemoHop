//go:build !windows

package desktop

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/readori/RemoHop/internal/cli"
)

// TestAllowCtrlAltDelStep: the administrator step "sas" is known, and where
// there is no such policy (not Windows) it fails with why, which the step
// reports; the app's AllowCtrlAltDel refuses off Windows.
func TestAllowCtrlAltDelStep(t *testing.T) {
	app, _ := startApp(t, "")
	old := runElevated
	t.Cleanup(func() { runElevated = old })
	runElevated = func(ctx context.Context, exe string, args []string) error {
		var out, errb bytes.Buffer
		runUnattendedHelper(ctx, &cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb}, args[1:])
		return nil
	}
	r, err := app.elevatedResult(context.Background(), "sas", "")
	if err == nil || r.SAS || !strings.Contains(r.SASError, "only available") {
		t.Errorf("sas step off Windows: %+v %v", r, err)
	}
	if err := app.AllowCtrlAltDel(context.Background()); err == nil {
		t.Error("AllowCtrlAltDel off Windows did not refuse")
	}
}
