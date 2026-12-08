package printq

import (
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The printer on a real Windows print spooler: install adds it, a document
// printed on it with no window reaches the host's queue as a PDF, and
// remove takes it away. It adds and removes a printer named RemoHop, so it
// runs only when REMOHOP_PRINT_E2E=1 asks for it, as an administrator (the
// CI runner). It ends with a RESULT line; a skip is not a pass.
func TestWinPrinterE2E(t *testing.T) {
	if os.Getenv("REMOHOP_PRINT_E2E") != "1" {
		t.Skip("set REMOHOP_PRINT_E2E=1 to add a RemoHop printer to this computer")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ps := func(script string) string {
		out, err := psRunCmd(ctx, psPrologue+script, nil)
		if err != nil {
			return strings.TrimSpace(out) + "\nerror: " + err.Error()
		}
		return strings.TrimSpace(out)
	}
	t.Logf("system:\n%s", ps(`
$os = Get-CimInstance Win32_OperatingSystem
"{0} {1}" -f $os.Caption, $os.Version
Get-Service Spooler | Format-List Status,StartType | Out-String
"Add-Printer parameters: " + ((Get-Command Add-Printer).Parameters.Keys -join ', ')
"drivers: " + ((Get-PrinterDriver | ForEach-Object Name) -join '; ')
"printers: " + ((Get-Printer | ForEach-Object Name) -join '; ')`))
	if s := ps(`(Get-Service Spooler).Status`); s != "Running" {
		t.Logf("starting the spooler: %s", ps(`Start-Service Spooler; (Get-Service Spooler).Status`))
	}

	dir := t.TempDir()
	t.Setenv("REMOHOP_CONFIG_DIR", dir)
	var token string
	redact := func(s string) string {
		if token == "" {
			return s
		}
		return strings.ReplaceAll(s, token, "<token>")
	}
	// What the printing system asks the printer, without the address.
	var mu sync.Mutex
	var seen []string
	ippTrace = func(r *http.Request, m *ippMessage, status uint16) {
		var b strings.Builder
		b.WriteString("op 0x" + strconv.FormatUint(uint64(m.code), 16) + " IPP " + strconv.Itoa(int(m.major)) + "." + strconv.Itoa(int(m.minor)))
		b.WriteString(" ua=" + r.UserAgent())
		for _, a := range m.attrs {
			switch a.name {
			case "requested-attributes", "document-format", "job-name", "operation", "document-format-preferred":
				var vals []string
				for _, v := range a.vals {
					vals = append(vals, string(v))
				}
				b.WriteString(" " + a.name + "=" + strings.Join(vals, ","))
			default:
				b.WriteString(" " + a.name)
			}
		}
		b.WriteString(" -> status 0x" + strconv.FormatUint(uint64(status), 16))
		mu.Lock()
		seen = append(seen, b.String())
		mu.Unlock()
	}
	defer func() { ippTrace = nil }()
	dumpIPP := func() {
		mu.Lock()
		defer mu.Unlock()
		for _, s := range seen {
			t.Logf("IPP request: %s", redact(s))
		}
		seen = nil
	}

	// What the host runs for printing.
	q, err := OpenQueue(filepath.Join(dir, QueueDir))
	if err != nil {
		t.Fatal(err)
	}
	old := configPoll
	configPoll = 200 * time.Millisecond
	defer func() { configPoll = old }()
	hostCtx, stopHost := context.WithCancel(ctx)
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		follow(hostCtx, dir, q, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	defer func() { stopHost(); <-hostDone }()

	env, out, errOut := testEnv()
	start := time.Now()
	code := runHostPrinter(ctx, env, []string{"install"})
	c, _ := LoadConfig(dir)
	if c != nil {
		token = c.Token
	}
	t.Logf("install: exit %d in %v\n%s%s", code, time.Since(start).Round(time.Millisecond), redact(out.String()), redact(errOut.String()))
	dumpIPP()
	defer func() {
		env, out, errOut := testEnv()
		code := runHostPrinter(context.Background(), env, []string{"remove"})
		t.Logf("remove: exit %d\n%s%s", code, redact(out.String()), redact(errOut.String()))
		if code != 0 {
			t.Error("remove failed")
		}
		if left := ps(`if (Get-Printer -Name RemoHop -ErrorAction SilentlyContinue) { 'yes' } else { 'no' }`); left != "no" {
			t.Errorf("after remove, a RemoHop printer is still there: %s", left)
		}
	}()
	if code != 0 {
		t.Logf("print service events:\n%s", redact(ps(`Get-WinEvent -LogName Microsoft-Windows-PrintService/Admin -MaxEvents 15 -ErrorAction SilentlyContinue | Format-List TimeCreated,Id,Message | Out-String`)))
		t.Logf("RESULT windows-printer FAIL install")
		t.FailNow()
	}
	t.Logf("printer:\n%s", redact(ps(`Get-Printer -Name RemoHop | Format-List Name,DriverName,PortName,Shared,Type,DeviceType,PrinterStatus | Out-String
Get-PrinterPort | Where-Object Name -eq (Get-Printer -Name RemoHop).PortName | Format-List * | Out-String`)))
	env, out, _ = testEnv()
	runHostPrinter(ctx, env, []string{"status"})
	if !strings.Contains(out.String(), "is installed") {
		t.Errorf("status: %s", redact(out.String()))
	}

	start = time.Now()
	t.Logf("print: %s", ps(`"Hello from the RemoHop printer test." | Out-Printer -Name RemoHop`))
	var jobs []Job
	for time.Since(start) < 90*time.Second {
		if jobs = q.List(); len(jobs) > 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	dumpIPP()
	if len(jobs) == 0 {
		t.Logf("spooler:\n%s", redact(ps(`Get-PrintJob -PrinterName RemoHop | Format-List * | Out-String
Get-Printer -Name RemoHop | Format-List * | Out-String
Get-WinEvent -LogName Microsoft-Windows-PrintService/Admin -MaxEvents 15 -ErrorAction SilentlyContinue | Format-List TimeCreated,Id,Message | Out-String`)))
		t.Logf("RESULT windows-printer FAIL no document reached the host within 90s")
		t.FailNow()
	}
	j, f, err := q.Open(jobs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 8)
	n, _ := io.ReadFull(f, head)
	f.Close()
	t.Logf("job: title %q, user %q, %d bytes, starts %q (%s), %v after printing", j.Title, j.User, j.Size, head[:n], hex.EncodeToString(head[:n]), time.Since(start).Round(time.Millisecond))
	if !strings.HasPrefix(string(head[:n]), "%PDF-") {
		t.Logf("RESULT windows-printer FAIL the document is not a PDF")
		t.FailNow()
	}
	t.Logf("RESULT windows-printer PASS: a document printed on RemoHop reached the host's queue as a %d-byte PDF", j.Size)
}

// The fallback the design doc mentions: the "Microsoft Print To PDF"
// driver on a raw TCP port of 127.0.0.1. Only run by hand, to compare.
func TestWinPrinterRawProbe(t *testing.T) {
	if os.Getenv("REMOHOP_PRINT_RAW_PROBE") != "1" {
		t.Skip("set REMOHOP_PRINT_RAW_PROBE=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan []byte, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(time.Minute))
		b, _ := io.ReadAll(conn)
		got <- b
	}()
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	out, err := psRunCmd(ctx, psPrologue+`
Add-PrinterPort -Name RemoHopProbePort -PrinterHostAddress 127.0.0.1 -PortNumber $env:P
Add-Printer -Name RemoHopProbe -DriverName 'Microsoft Print To PDF' -PortName RemoHopProbePort
"Hello from the raw probe." | Out-Printer -Name RemoHopProbe
`, []string{"P=" + port})
	t.Logf("add and print: %s %v", out, err)
	defer psRunCmd(context.Background(), psPrologue+`Remove-Printer -Name RemoHopProbe; Remove-PrinterPort -Name RemoHopProbePort`, nil)
	select {
	case b := <-got:
		n := min(len(b), 16)
		t.Logf("RESULT raw-probe %d bytes, starts %q", len(b), b[:n])
	case <-time.After(90 * time.Second):
		t.Logf("RESULT raw-probe nothing within 90s")
	}
}
