package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/svc/printq"
)

const testPDF = "%PDF-1.4\n1 0 obj << >> endobj\ntrailer << >>\n%%EOF\n"

func printRig(t *testing.T) (*rig, *printq.Queue) {
	t.Helper()
	q, err := printq.OpenQueue(filepath.Join(t.TempDir(), "print-jobs"))
	if err != nil {
		t.Fatal(err)
	}
	reg := peer.NewRegistry()
	reg.Handle(printq.Service, printq.Serve(q, true))
	return newRigServing(t, peertest.Options{}, reg), q
}

func (r *rig) printPoll(t *testing.T, v uint64) printPage {
	t.Helper()
	var pg printPage
	if code := r.jsonCall("GET", "api/v1/print?"+r.q("v", itoa(v)), nil, &pg); code != 200 {
		t.Fatalf("print poll: %d %+v", code, pg)
	}
	return pg
}

func (r *rig) printDoc(t *testing.T, id string, save bool) (*http.Response, string) {
	t.Helper()
	var tk struct{ Ticket string }
	r.jsonCall("POST", "api/v1/ticket", map[string]any{"purpose": "dl"}, &tk)
	params := []string{"id", id, "t", tk.Ticket}
	if save {
		params = append(params, "save", "1")
	}
	resp, err := http.Get(r.base + "api/v1/print/doc?" + r.q(params...))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestPrintAPI(t *testing.T) {
	r, q := printRig(t)
	pg := r.printPoll(t, 0)
	if pg.State != "open" || !pg.Printer || len(pg.Jobs) != 0 {
		t.Fatalf("first poll: %+v", pg)
	}

	// A long poll wakes when something is printed on the host.
	got := make(chan printPage, 1)
	go func() {
		var next printPage
		r.jsonCall("GET", "api/v1/print?"+r.q("v", itoa(pg.V)), nil, &next)
		got <- next
	}()
	time.Sleep(200 * time.Millisecond)
	job, err := q.Add("Invoice \x1b]0;x\x07 2026", "alice", strings.NewReader(testPDF))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case pg = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("the poll did not wake")
	}
	if len(pg.Jobs) != 1 || pg.Jobs[0].ID != job.ID || pg.Jobs[0].Size != int64(len(testPDF)) || strings.ContainsRune(pg.Jobs[0].Title, 0x1b) {
		t.Fatalf("after printing: %+v", pg)
	}

	resp, body := r.printDoc(t, job.ID, false)
	if resp.StatusCode != 200 || body != testPDF || resp.Header.Get("Content-Type") != "application/pdf" ||
		!strings.HasPrefix(resp.Header.Get("Content-Disposition"), "inline") || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("open: %d %v %q", resp.StatusCode, resp.Header, body)
	}
	resp, body = r.printDoc(t, job.ID, true)
	if resp.StatusCode != 200 || body != testPDF || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") ||
		!strings.Contains(resp.Header.Get("Content-Disposition"), ".pdf") {
		t.Fatalf("save: %d %v", resp.StatusCode, resp.Header)
	}
	// Without a ticket: refused.
	if resp, err := http.Get(r.base + "api/v1/print/doc?" + r.q("id", job.ID)); err != nil || resp.StatusCode == 200 {
		t.Fatalf("no ticket: %v %v", resp, err)
	}
	resp, _ = r.printDoc(t, strings.Repeat("0", 32), false)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("an unknown document: %d", resp.StatusCode)
	}

	var ok struct{ OK bool }
	if code := r.jsonCall("POST", "api/v1/print/done", map[string]any{"c": r.key, "id": job.ID}, &ok); code != 200 || !ok.OK {
		t.Fatalf("done: %d", code)
	}
	if len(q.List()) != 0 {
		t.Fatal("the host kept the document")
	}
	var e struct{ Error apiError }
	if code := r.jsonCall("POST", "api/v1/print/done", map[string]any{"c": r.key, "id": job.ID}, &e); code != http.StatusConflict || e.Error.Code != "host_refused" {
		t.Fatalf("done twice: %d %+v", code, e)
	}
	pg = r.printPoll(t, pg.V)
	if len(pg.Jobs) != 0 {
		t.Fatalf("after done: %+v", pg)
	}
}

// In the desktop app the gateway opens a document with the computer's own
// PDF viewer (Config.OpenDocument), and the poll says so; only a PDF
// gets there.
func TestPrintOpenHere(t *testing.T) {
	qdir := filepath.Join(t.TempDir(), "print-jobs")
	q, err := printq.OpenQueue(qdir)
	if err != nil {
		t.Fatal(err)
	}
	reg := peer.NewRegistry()
	reg.Handle(printq.Service, printq.Serve(q, true))
	type opened struct{ name, body string }
	got := make(chan opened, 4)
	var fail atomic.Bool
	r := newRigConfig(t, peertest.Options{}, reg, func(c *Config) {
		c.OpenDocument = func(name string, rd io.Reader) error {
			b, _ := io.ReadAll(rd)
			got <- opened{name, string(b)}
			if fail.Load() {
				return errors.New("no viewer")
			}
			return nil
		}
	})
	if pg := r.printPoll(t, 0); !pg.Here {
		t.Fatalf("poll: %+v (want here)", pg)
	}
	job, err := q.Add("Invoice \x1b[31m.pdf", "alice", strings.NewReader(testPDF))
	if err != nil {
		t.Fatal(err)
	}
	var ok struct{ OK bool }
	if code := r.jsonCall("POST", "api/v1/print/open", map[string]any{"c": r.key, "id": job.ID}, &ok); code != 200 || !ok.OK {
		t.Fatalf("open: %d", code)
	}
	if o := <-got; o.body != testPDF || strings.ContainsRune(o.name, 0x1b) || !strings.HasPrefix(o.name, "Invoice") {
		t.Fatalf("opened %+v", o)
	}
	if len(q.List()) != 1 {
		t.Fatal("opening took the document off the host")
	}
	// The viewer failing is the page's error to show.
	fail.Store(true)
	var e struct{ Error apiError }
	if code := r.jsonCall("POST", "api/v1/print/open", map[string]any{"c": r.key, "id": job.ID}, &e); code != 500 || e.Error.Code != "open_failed" || e.Error.Message != "no viewer" {
		t.Fatalf("failing viewer: %d %+v", code, e)
	}
	<-got
	fail.Store(false)
	// Not a PDF (the host's file changed under it): refused, not opened.
	if err := os.WriteFile(filepath.Join(qdir, job.ID+".pdf"), []byte(strings.Repeat("M", len(testPDF))), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := r.jsonCall("POST", "api/v1/print/open", map[string]any{"c": r.key, "id": job.ID}, &e); code != http.StatusConflict || e.Error.Code != "not_pdf" {
		t.Fatalf("not a PDF: %d %+v", code, e)
	}
	select {
	case o := <-got:
		t.Fatalf("opened what is not a PDF: %+v", o)
	default:
	}

	// A gateway that opens nothing itself: the poll does not say here, and
	// print/open is not there.
	r2, _ := printRig(t)
	if pg := r2.printPoll(t, 0); pg.Here {
		t.Fatalf("plain gateway poll: %+v", pg)
	}
	if code := r2.jsonCall("POST", "api/v1/print/open", map[string]any{"c": r2.key, "id": job.ID}, &e); code != http.StatusNotFound {
		t.Fatalf("plain gateway open: %d", code)
	}
	// Only a loopback gateway without a login may have it.
	if _, err := New(Config{Listen: "127.0.0.1:0", PasswordFile: "x", OpenDocument: func(string, io.Reader) error { return nil }}); err == nil {
		t.Fatal("a gateway with a login took OpenDocument")
	}
}

// A host without remote printing (an older version) says so.
func TestPrintAPIOlderHost(t *testing.T) {
	r := newRigServing(t, peertest.Options{}, peer.NewRegistry())
	pg := r.printPoll(t, 0)
	if pg.State != "no_print" || pg.Printer || len(pg.Jobs) != 0 {
		t.Fatalf("%+v", pg)
	}
	var e struct{ Error apiError }
	body, _ := json.Marshal(map[string]any{"c": r.key, "id": strings.Repeat("0", 32)})
	code, b := r.do("POST", "api/v1/print/done", strings.NewReader(string(body)), map[string]string{"Content-Type": "application/json"})
	json.Unmarshal(b, &e)
	if code != http.StatusConflict || e.Error.Code != "no_print" {
		t.Fatalf("done: %d %s", code, b)
	}
}

// The console's printing panel (print.js) in a real browser: see
// testdata/desktop_print.js.
func TestDesktopTabPrint(t *testing.T) {
	j := runDesktopScript(t, "desktop_print.js")
	type look struct {
		Button, Expanded, Open, Markup bool
		Text, Err                      string
		Rows, Buttons                  []string
	}
	var res struct {
		Fatal                   string
		Errors                  []string
		Waiting, Fresh, Removed look
		Empty, Other            look
		Opened                  []struct{ URL, Opener string }
		Saved                   []string
		Calls                   []struct {
			Method, Path string
			Body         struct{ C, ID string }
		}
		InflightHidden int
		XSS            bool
		HereErr        string
		HereCalls      []struct {
			Method, Path string
			Body         struct{ C, ID string }
		}
		HereOpened []any
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	if l := res.Waiting; !l.Button || l.Text != `d.pr.btn {"n":1}` || l.Open {
		t.Errorf("a document waiting from before: %+v (want it counted, the panel shut)", l)
	}
	if l := res.Fresh; !l.Open || !l.Expanded || len(l.Rows) != 2 || l.Markup || res.XSS ||
		l.Rows[1] != `<img src=x onerror="window.__xss=1"><b>Invoice</b>` || strings.Join(l.Buttons, ",") != "d.pr.open,d.pr.save,d.pr.remove" {
		t.Errorf("a document printed now: %+v (script ran: %v)", l, res.XSS)
	}
	if len(res.Opened) != 1 || !strings.Contains(res.Opened[0].URL, "/api/print/doc?") || !strings.Contains(res.Opened[0].URL, "id=b") ||
		strings.Contains(res.Opened[0].URL, "save=") || res.Opened[0].Opener != "" {
		t.Errorf("Open: %+v", res.Opened)
	}
	if len(res.Saved) != 1 || !strings.Contains(res.Saved[0], "id=b") || !strings.Contains(res.Saved[0], "save=1") {
		t.Errorf("Save: %q", res.Saved)
	}
	if len(res.Calls) != 1 || res.Calls[0].Path != "print/done" || res.Calls[0].Body.ID != "a" || res.Calls[0].Body.C != "P" {
		t.Errorf("Remove: %+v", res.Calls)
	}
	if l := res.Removed; len(l.Rows) != 1 || !l.Button {
		t.Errorf("after one removal: %+v", l)
	}
	if l := res.Empty; l.Button || l.Open {
		t.Errorf("no documents: %+v", l)
	}
	if l := res.Other; l.Button || l.Open || len(l.Rows) != 0 {
		t.Errorf("another host: %+v", l)
	}
	if res.InflightHidden != 0 {
		t.Errorf("polls left open after hiding: %d", res.InflightHidden)
	}
	if len(res.HereCalls) != 2 || res.HereCalls[0].Path != "print/open" || res.HereCalls[0].Method != "POST" ||
		res.HereCalls[0].Body.C != "R" || res.HereCalls[0].Body.ID != "r" || len(res.HereOpened) != 0 {
		t.Errorf("Open in the desktop app: calls %+v, tabs %v", res.HereCalls, res.HereOpened)
	}
	if !strings.HasPrefix(res.HereErr, "d.pr.failed") {
		t.Errorf("Open failing in the desktop app: %q", res.HereErr)
	}
}
