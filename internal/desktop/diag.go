package desktop

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/redact"
)

// The diagnostic report: what support needs to follow a problem (versions,
// system, the app's state, its recent log) as one plain-text file the user
// saves and sends. It is written only when the user asks, to the Downloads
// folder, and goes through the same redaction as the mobile apps' report:
// no passwords, tokens or keys. Host IDs, names and addresses stay.

// diagLogLines bounds how much of desktop.log goes into a report, and
// serviceLogLines how much of the unattended-access service's log.
const (
	diagLogLines    = 3000
	serviceLogLines = 2000
)

// serviceLogPart is the unattended-access service's log in a report, when
// the user asked for it: its last lines, or why they are not there.
type serviceLogPart struct {
	asked bool
	lines []string
	why   string
}

// DiagnosticsReport builds the report's text.
func (a *App) DiagnosticsReport(ui UIInfo) string { return a.diagnosticsReport(ui, serviceLogPart{}) }

func (a *App) diagnosticsReport(ui UIInfo, svc serviceLogPart) string {
	st := a.State()
	un := a.UnattendedState()
	var b strings.Builder
	line := func(k, v string) { fmt.Fprintf(&b, "%-21s%s\n", k+":", v) }
	b.WriteString("RemoHop diagnostic report (desktop app)\n=======================================\n")
	line("Generated", time.Now().UTC().Format(time.RFC3339))
	line("App", cli.Version)
	line("System", osVersion()+" ("+runtime.GOOS+"/"+runtime.GOARCH+")")
	engine := "browser window"
	if ui.Native {
		engine = ui.Engine
	}
	line("Window", strings.TrimSpace(engine))
	line("Language", nonEmpty(st.Lang, "system"))
	server := st.Server.Mode
	if st.Server.Mode == serverCustom {
		server += " (" + st.Server.Addr + ")"
	}
	line("Rendezvous server", server)
	in := st.Incoming
	line("Incoming", fmt.Sprintf("on=%v phase=%s online=%v transport=%s", in.On, in.Phase, in.Online, nonEmpty(in.Transport, "-")))
	if in.Error != "" {
		line("Incoming error", in.ErrorCode+": "+in.Error)
	}
	line("Connected now", fmt.Sprint(len(in.Sessions)))
	line("Unattended", fmt.Sprintf("available=%v installed=%v running=%v", un.Available, un.Installed, un.Running))
	if un.Other != "" {
		line("Background service", "not this app's; it uses the settings in "+un.Other)
	}
	if un.StatusError != "" {
		line("Service status error", un.StatusError)
	}
	if runtime.GOOS == "windows" {
		line("Elevated", fmt.Sprint(processElevated()))
	}
	if un.Error != "" {
		line("Unattended error", un.Error)
	}
	line("Updates", fmt.Sprintf("auto=%v install=%s latest=%s", st.Update.Auto, st.Update.Method.Kind, nonEmpty(st.Update.Latest, "-")))
	if exe, err := os.Executable(); err == nil {
		line("Program", exe)
	}
	b.WriteString("\nSaved by the user from the app. Passwords, tokens and private keys are removed; host IDs, host names and IP addresses are kept.\n\n---- log ----\n")
	for _, l := range tail(filepath.Join(a.dir, "desktop.log"), diagLogLines) {
		b.WriteString(redact.Text(l))
		b.WriteByte('\n')
	}
	if svc.asked {
		b.WriteString("\n---- unattended-access service log ----\n")
		if svc.why != "" {
			b.WriteString("(not included: " + svc.why + ")\n")
		}
		for _, l := range svc.lines {
			b.WriteString(redact.Text(l))
			b.WriteByte('\n')
		}
	}
	return redact.Text(b.String())
}

// ExportDiagnostics writes the report to the user's Downloads folder (or the
// temporary directory) and shows it in the file manager. It returns the
// file's path. withService adds the end of the unattended-access service's
// log (ServiceLog); a report is written even when that cannot be read, and
// says why it is not there.
func (a *App) ExportDiagnostics(ctx context.Context, ui UIInfo, withService bool) (string, error) {
	var svc serviceLogPart
	if withService {
		svc.asked = true
		lines, err := a.ServiceLog(ctx)
		if err != nil {
			a.log.Info("the service's log is not in the diagnostic report", "err", err)
			svc.why = err.Error()
		}
		svc.lines = lines
	}
	dir := downloadsDir()
	name := "remohop-diagnostics-" + time.Now().Format("20060102-150405") + ".txt"
	path := filepath.Join(dir, name)
	text := a.diagnosticsReport(ui, svc)
	if runtime.GOOS == "windows" {
		text = strings.ReplaceAll(text, "\n", "\r\n") // Notepad on older Windows
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		return "", err
	}
	a.log.Info("diagnostic report saved", "path", path)
	if err := revealFile(path); err != nil {
		a.log.Info("could not show the report in the file manager", "err", err)
	}
	return path, nil
}

func downloadsDir() string {
	if home, err := os.UserHomeDir(); err == nil {
		d := filepath.Join(home, "Downloads")
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			return d
		}
		return home
	}
	return os.TempDir()
}

// tail returns the last n lines of a file (none if it cannot be read).
func tail(path string, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > 2*n {
			lines = append(lines[:0], lines[len(lines)-n:]...)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// ServiceLog returns the last lines of the unattended-access service's log,
// redacted. On Windows the log (service.log in %ProgramData%\RemoHop) is
// readable by administrators only, so an administrator step reads it (one
// UAC prompt). On macOS and Linux the service is the user's own, and its
// log is read here (`remohop service logs --user`).
func (a *App) ServiceLog(ctx context.Context) ([]string, error) {
	if runtime.GOOS == "windows" {
		r, err := a.elevatedResult(ctx, "logs", "")
		if err != nil {
			return nil, err
		}
		return splitLog(r.Log), nil
	}
	c := cli.Lookup("service")
	if c == nil {
		return nil, errors.New("this program cannot manage services")
	}
	var out, errb bytes.Buffer
	if code := c.Run(ctx, &cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb},
		[]string{"logs", "--user", "-n", fmt.Sprint(serviceLogLines)}); code != 0 {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = "the service's log could not be read"
		}
		return nil, errors.New(cli.Sanitize(msg))
	}
	lines := splitLog(out.String())
	for i, l := range lines {
		lines[i] = redact.Text(l)
	}
	return lines, nil
}

// splitLog splits a log's text into lines, the last n at most.
func splitLog(s string) []string {
	s = strings.TrimRight(s, "\r\n")
	if s == "" {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) > serviceLogLines {
		lines = lines[len(lines)-serviceLogLines:]
	}
	return lines
}
