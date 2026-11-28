//go:build !windows

package desktop

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/readori/RemoHop/internal/cli"
)

// TestServiceLogStep: the administrator step "logs" (Windows), run
// in-process in place of the elevated one, returns the end of the
// service's log with its secrets removed, and the report has it; a report
// whose service log could not be read says why.
func TestServiceLogStep(t *testing.T) {
	app, _ := startApp(t, "")
	old := runElevated
	t.Cleanup(func() { runElevated = old })
	runElevated = func(ctx context.Context, exe string, args []string) error {
		var out, errb bytes.Buffer
		runUnattendedHelper(ctx, &cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb}, args[1:])
		return nil
	}
	pd := t.TempDir()
	t.Setenv("ProgramData", pd)

	// No log yet.
	if _, err := app.elevatedResult(context.Background(), "logs", ""); err == nil || !strings.Contains(err.Error(), "no log") {
		t.Fatalf("without a log: %v", err)
	}

	var log strings.Builder
	for i := 0; i < serviceLogLines+30; i++ {
		log.WriteString("time=x level=INFO msg=service-filler\n")
	}
	log.WriteString(`time=y level=WARN msg="access request timeout" n=3 password=hunter2-secret token=abcdefghijklmnopqrstuvwxyz0123456789` + "\n")
	if err := os.MkdirAll(filepath.Join(pd, "RemoHop"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pd, "RemoHop", "service.log"), []byte(log.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := app.elevatedResult(context.Background(), "logs", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"hunter2-secret", "abcdefghijklmnopqrstuvwxyz0123456789"} {
		if strings.Contains(r.Log, gone) {
			t.Errorf("the step's result holds a secret: %q", gone)
		}
	}
	if !strings.Contains(r.Log, "access request timeout") {
		t.Errorf("the step's result lacks the last line")
	}
	lines := splitLog(r.Log)
	if len(lines) > serviceLogLines {
		t.Errorf("%d lines, more than %d", len(lines), serviceLogLines)
	}

	rep := app.diagnosticsReport(UIInfo{}, serviceLogPart{asked: true, lines: lines})
	if !strings.Contains(rep, "---- unattended-access service log ----") || !strings.Contains(rep, "access request timeout") {
		t.Errorf("the report lacks the service's log")
	}
	rep = app.diagnosticsReport(UIInfo{}, serviceLogPart{asked: true, why: "the administrator prompt was cancelled"})
	if !strings.Contains(rep, "(not included: the administrator prompt was cancelled)") {
		t.Errorf("the report does not say why the service's log is missing")
	}
	if rep := app.DiagnosticsReport(UIInfo{}); strings.Contains(rep, "service log") {
		t.Errorf("a report without the service's log has its section")
	}
}

// On macOS and Linux the user's own service's log is read in-process
// (`service logs --user`); a program without the service command says so
// rather than fail the report.
func TestUserServiceLog(t *testing.T) {
	app, _ := startApp(t, "")
	if cli.Lookup("service") != nil {
		t.Skip("this test binary has the service command")
	}
	if _, err := app.ServiceLog(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot manage services") {
		t.Fatalf("ServiceLog: %v", err)
	}
}
