package printq

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"testing"
)

// On Windows, install, remove and status run fixed PowerShell scripts that
// take the printer's name and address from their environment, and install
// answers the printing system's questions itself while the host does not
// run.
func TestInstallAndRemoveWindows(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("REMOHOP_CONFIG_DIR", dir)
	goos = "windows"
	t.Cleanup(func() { goos = runtime.GOOS })
	type call struct {
		script string
		env    map[string]string
	}
	var calls []call
	fail, installed, answered := false, false, false
	psRun = func(ctx context.Context, script string, env []string) (string, error) {
		m := map[string]string{}
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			m[k] = v
		}
		calls = append(calls, call{script, m})
		if fail {
			return "", errors.New("Access was denied.")
		}
		switch script {
		case winInstallScript:
			c, _ := LoadConfig(dir)
			answered = ippAnswers(ctx, c)
			installed = true
		case winRemoveScript:
			installed = false
		case winStatusScript:
			if installed {
				return "yes\r\n", nil
			}
			return "no\r\n", nil
		}
		return "", nil
	}
	t.Cleanup(func() { psRun = psRunCmd })
	elevated = func() bool { return false }
	t.Cleanup(func() { elevated = processElevated })
	lpadmin = func(context.Context, ...string) error { t.Error("lpadmin on Windows"); return nil }
	t.Cleanup(func() { lpadmin = lpadminCmd })

	env, out, errOut := testEnv()
	if code := runHostPrinter(context.Background(), env, []string{"install"}); code != 0 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	c, _ := LoadConfig(dir)
	if c == nil || len(calls) != 1 || calls[0].script != winInstallScript {
		t.Fatalf("install: %v %+v", c, calls)
	}
	if e := calls[0].env; e["REMOHOP_PRINTER"] != PrinterName || e["REMOHOP_PRINTER_URL"] != c.URI() || e["REMOHOP_PRINTER_INFO"] != printerInfo {
		t.Fatalf("install environment: %v", e)
	}
	if !answered {
		t.Fatal("nothing answered at the printer's address while Windows added it")
	}
	if ippAnswers(context.Background(), c) {
		t.Fatal("install left its IPP server running")
	}
	if !strings.Contains(out.String(), "Added the printer") {
		t.Fatalf("output: %s", out)
	}
	// No value is spliced into the scripts.
	for _, s := range []string{winInstallScript, winRemoveScript, winStatusScript} {
		if strings.Contains(s, PrinterName) || strings.Contains(s, "127.0.0.1") || !strings.HasPrefix(s, psPrologue) {
			t.Fatalf("script:\n%s", s)
		}
	}

	out.Reset()
	runHostPrinter(context.Background(), env, []string{"status"})
	if !strings.Contains(out.String(), "is installed") {
		t.Fatalf("status: %s", out)
	}
	installed = false
	out.Reset()
	runHostPrinter(context.Background(), env, []string{"status"})
	if !strings.Contains(out.String(), "Windows has no printer named RemoHop") {
		t.Fatalf("status without the Windows printer: %s", out)
	}
	installed = true

	fail = true
	errOut.Reset()
	if code := runHostPrinter(context.Background(), env, []string{"remove"}); code == 0 ||
		!strings.Contains(errOut.String(), "Access was denied") || !strings.Contains(errOut.String(), "Run as administrator") {
		t.Fatalf("a failed remove: %d %s", code, errOut)
	}
	if c, _ := LoadConfig(dir); c == nil {
		t.Fatal("a failed remove forgot the printer")
	}
	errOut.Reset()
	if code := runHostPrinter(context.Background(), env, []string{"install"}); code == 0 || !strings.Contains(errOut.String(), "`remohop host printer install`") {
		t.Fatalf("a failed install: %d %s", code, errOut)
	}
	fail = false
	if code := runHostPrinter(context.Background(), env, []string{"remove"}); code != 0 || installed {
		t.Fatalf("remove: %d", code)
	}
	if c, _ := LoadConfig(dir); c != nil {
		t.Fatal("remove kept the configuration")
	}
}

// While the host serves the printer, install leaves it to the host.
func TestInstallWindowsWithHostRunning(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("REMOHOP_CONFIG_DIR", dir)
	goos = "windows"
	t.Cleanup(func() { goos = runtime.GOOS })
	c, err := newConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := saveConfig(dir, c); err != nil {
		t.Fatal(err)
	}
	stop, err := serveIPP(&c, newQueue(t), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	psRun = func(ctx context.Context, script string, env []string) (string, error) {
		if !ippAnswers(ctx, &c) {
			return "", errors.New("the printer did not answer")
		}
		return "", nil
	}
	t.Cleanup(func() { psRun = psRunCmd })
	env, _, errOut := testEnv()
	if code := runHostPrinter(context.Background(), env, []string{"install"}); code != 0 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	if !ippAnswers(context.Background(), &c) {
		t.Fatal("install stopped the host's printer")
	}
}

// A collection as RFC 8010 section 3.1.6 writes it, and the other value
// types the printer's attributes use.
func TestCollectionEncoding(t *testing.T) {
	r := &response{}
	r.collection("media-col", []member{
		{name: "media-size", sub: []member{intMember("x-dimension", 21000)}},
		{name: "media-type", tag: tagKeyword, val: []byte("stationery")},
	})
	field := func(tag byte, name, val string) []byte { return appendAttr(nil, tag, name, val) }
	var want []byte
	want = append(want, field(tagBeginCol, "media-col", "")...)
	want = append(want, field(tagMemberName, "", "media-size")...)
	want = append(want, field(tagBeginCol, "", "")...)
	want = append(want, field(tagMemberName, "", "x-dimension")...)
	want = append(want, field(tagInteger, "", "\x00\x00\x52\x08")...)
	want = append(want, field(tagEndCol, "", "")...)
	want = append(want, field(tagMemberName, "", "media-type")...)
	want = append(want, field(tagKeyword, "", "stationery")...)
	want = append(want, field(tagEndCol, "", "")...)
	if string(r.buf) != string(want) {
		t.Fatalf("got  %x\nwant %x", r.buf, want)
	}
	r = &response{}
	r.resolution("printer-resolution-default", 600)
	r.rangeInt("copies-supported", 1, 1)
	want = append(field(tagResolution, "printer-resolution-default", "\x00\x00\x02\x58\x00\x00\x02\x58\x03"),
		field(tagRange, "copies-supported", "\x00\x00\x00\x01\x00\x00\x00\x01")...)
	if string(r.buf) != string(want) {
		t.Fatalf("got  %x\nwant %x", r.buf, want)
	}
}
