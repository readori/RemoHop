package printq

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/grant"
	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/perm"
)

const pdf = "%PDF-1.4\n1 0 obj << >> endobj\ntrailer << >>\n%%EOF\n"

func TestServiceIsAFileFeature(t *testing.T) {
	if f, ok := perm.Of(Service); !ok || f != perm.File {
		t.Fatalf("%s is in feature %q (%v), want %q", Service, f, ok, perm.File)
	}
}

func newQueue(t *testing.T) *Queue {
	t.Helper()
	q, err := OpenQueue(filepath.Join(t.TempDir(), QueueDir))
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func TestQueue(t *testing.T) {
	q := newQueue(t)
	changed := q.Changed()
	a, err := q.Add("Report\x1b[2J‮.pdf", "alice", strings.NewReader(pdf))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("adding a job did not tell the watchers")
	}
	if a.Title != "Report [2J .pdf" || a.User != "alice" || a.Size != int64(len(pdf)) || !validID(a.ID) {
		t.Fatalf("job: %+v", a)
	}
	b, err := q.Add("", "", strings.NewReader("junk before "+pdf))
	if err != nil {
		t.Fatal(err)
	}
	if b.Title != "Document" || b.User != "" {
		t.Fatalf("untitled job: %+v", b)
	}
	if _, err := q.Add("x", "", strings.NewReader("plain text")); err != errNotPDF {
		t.Fatalf("a text document: %v", err)
	}
	if got := q.List(); len(got) != 2 || got[0].ID != a.ID && got[1].ID != a.ID {
		t.Fatalf("list: %+v", got)
	}
	j, f, err := q.Open(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(f)
	f.Close()
	if string(data) != pdf || j.ID != a.ID {
		t.Fatalf("document: %q", data)
	}
	for _, bad := range []string{"../x", "", strings.Repeat("g", 32)} {
		if _, _, err := q.Open(bad); err == nil {
			t.Errorf("opened %q", bad)
		}
	}
	if err := q.Remove(a.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Remove(a.ID); err == nil {
		t.Fatal("removed twice")
	}
	if got := q.List(); len(got) != 1 || got[0].ID != b.ID {
		t.Fatalf("after removing: %+v", got)
	}
	// Nothing else is left in the folder: the upload's temporary file went.
	ents, _ := os.ReadDir(q.dir)
	if len(ents) != 2 {
		t.Fatalf("folder: %v", ents)
	}
}

func TestQueueExpires(t *testing.T) {
	q := newQueue(t)
	a, _ := q.Add("old", "", strings.NewReader(pdf))
	b, _ := q.Add("new", "", strings.NewReader(pdf))
	old := time.Now().Add(-jobMaxAge - time.Hour)
	os.Chtimes(filepath.Join(q.dir, a.ID+".json"), old, old)
	os.Chtimes(filepath.Join(q.dir, a.ID+".pdf"), old, old)
	// A description whose document is gone.
	os.Remove(filepath.Join(q.dir, b.ID+".pdf"))
	q.expire()
	if got := q.List(); len(got) != 0 {
		t.Fatalf("left: %+v", got)
	}
	if ents, _ := os.ReadDir(q.dir); len(ents) != 0 {
		t.Fatalf("folder: %v", ents)
	}
}

func TestQueueFull(t *testing.T) {
	q := newQueue(t)
	for i := range MaxJobs {
		if _, err := q.Add("x", "", strings.NewReader(pdf)); err != nil {
			t.Fatal(i, err)
		}
	}
	if _, err := q.Add("x", "", strings.NewReader(pdf)); err != errQueueFull {
		t.Fatalf("one too many: %v", err)
	}
}

// ---- IPP ----

type ippReq struct{ buf []byte }

func newIPPReq(op uint16, id uint32) *ippReq {
	r := &ippReq{}
	r.buf = append(r.buf, 2, 0)
	r.buf = binary.BigEndian.AppendUint16(r.buf, op)
	r.buf = binary.BigEndian.AppendUint32(r.buf, id)
	r.buf = append(r.buf, tagOperation)
	r.add(tagCharset, "attributes-charset", "utf-8")
	r.add(tagLanguage, "attributes-natural-language", "en")
	return r
}

func (r *ippReq) add(tag byte, name string, vals ...string) *ippReq {
	for i, v := range vals {
		n := name
		if i > 0 {
			n = ""
		}
		r.buf = append(r.buf, tag)
		r.buf = binary.BigEndian.AppendUint16(r.buf, uint16(len(n)))
		r.buf = append(r.buf, n...)
		r.buf = binary.BigEndian.AppendUint16(r.buf, uint16(len(v)))
		r.buf = append(r.buf, v...)
	}
	return r
}

func (r *ippReq) int(name string, v int32) *ippReq {
	return r.add(tagInteger, name, string(binary.BigEndian.AppendUint32(nil, uint32(v))))
}

func (r *ippReq) body(doc string) []byte { return append(append(r.buf, tagEnd), doc...) }

func newIPPServer(t *testing.T) (*ippServer, *httptest.Server) {
	t.Helper()
	s := &ippServer{q: newQueue(t), path: "/ipp/print/" + strings.Repeat("ab", 16), start: time.Now(), log: slog.New(slog.DiscardHandler)}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, srv
}

func post(t *testing.T, url, ctype string, body []byte) (*http.Response, *ippMessage) {
	t.Helper()
	resp, err := http.Post(url, ctype, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp, nil
	}
	m, err := readMessage(bufio.NewReader(resp.Body))
	if err != nil {
		t.Fatal(err)
	}
	return resp, m
}

func (m *ippMessage) find(group byte, name string) [][]byte {
	for _, a := range m.attrs {
		if a.group == group && a.name == name {
			return a.vals
		}
	}
	return nil
}

func TestIPPPrintJob(t *testing.T) {
	s, srv := newIPPServer(t)
	url := srv.URL + s.path

	_, m := post(t, url, "application/ipp", newIPPReq(opGetPrinterAttribute, 1).add(tagURI, "printer-uri", "ipp://x").body(""))
	if m.code != statusOK || m.requestID != 1 {
		t.Fatalf("printer attributes: %v", m)
	}
	formats := m.find(tagPrinter, "document-format-supported")
	if len(formats) != 2 || string(formats[0]) != "application/pdf" {
		t.Fatalf("formats: %q", formats)
	}
	if ops := m.find(tagPrinter, "operations-supported"); len(ops) != 6 {
		t.Fatalf("operations: %d", len(ops))
	}
	// What the Windows IPP class driver needs besides.
	uuid := m.find(tagPrinter, "printer-uuid")
	if len(uuid) != 1 || !regexp.MustCompile(`^urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).Match(uuid[0]) ||
		strings.Contains(string(uuid[0]), strings.Repeat("ab", 4)) {
		t.Fatalf("printer-uuid: %q", uuid)
	}
	if string(uuid[0]) != printerUUID(s.path) || printerUUID(s.path) == printerUUID("/ipp/print/other") {
		t.Fatal("printer-uuid does not follow the address")
	}
	if p := m.find(tagPrinter, "document-format-preferred"); len(p) != 1 || string(p[0]) != "application/pdf" {
		t.Fatalf("document-format-preferred: %q", p)
	}
	for _, name := range []string{"printer-device-id", "media-supported", "media-col-database", "media-col-default", "sides-supported", "printer-resolution-supported", "copies-supported"} {
		if len(m.find(tagPrinter, name)) == 0 {
			t.Errorf("no %s", name)
		}
	}

	req := newIPPReq(opPrintJob, 2).add(tagURI, "printer-uri", "ipp://x").
		add(tagName, "requesting-user-name", "alice").add(tagName, "job-name", "12 - Letter to Bob").
		add(tagMIME, "document-format", "application/pdf")
	// A job attribute with a collection, which CUPS sends: skipped.
	req.buf = append(req.buf, tagJob)
	req.add(0x34, "media-col", "").add(0x4A, "", "media-size").add(0x37, "", "")
	_, m = post(t, url, "application/ipp", req.body(pdf))
	if m.code != statusOK {
		t.Fatalf("print: %v", m)
	}
	if st := m.find(tagJob, "job-state"); len(st) != 1 || binary.BigEndian.Uint32(st[0]) != 9 {
		t.Fatalf("job state: %v", st)
	}
	jobs := s.q.List()
	if len(jobs) != 1 || jobs[0].Title != "Letter to Bob" || jobs[0].User != "alice" {
		t.Fatalf("queue: %+v", jobs)
	}
	_, m = post(t, url, "application/ipp", newIPPReq(opGetJobAttributes, 3).int("job-id", 1).body(""))
	if m.code != statusOK {
		t.Fatalf("job attributes: %v", m)
	}
	_, m = post(t, url, "application/ipp", newIPPReq(opGetJobAttributes, 4).int("job-id", 2).body(""))
	if m.code != statusNotFound {
		t.Fatalf("an unknown job: %v", m)
	}

	// Refusals.
	_, m = post(t, url, "application/ipp", newIPPReq(opPrintJob, 5).add(tagMIME, "document-format", "text/plain").body("hi"))
	if m.code != statusDocumentFormat {
		t.Fatalf("text: %v", m)
	}
	_, m = post(t, url, "application/ipp", newIPPReq(opPrintJob, 6).body("not a pdf"))
	if m.code != statusDocumentFormat {
		t.Fatalf("not a PDF: %v", m)
	}
	_, m = post(t, url, "application/ipp", newIPPReq(0x0005, 7).body("")) // Create-Job
	if m.code != statusOperationUnsupported {
		t.Fatalf("create job: %v", m)
	}
	bad := newIPPReq(opGetPrinterAttribute, 8).body("")
	bad[0] = 9
	if _, m = post(t, url, "application/ipp", bad); m.code != statusVersionUnsupported {
		t.Fatalf("IPP 9: %v", m)
	}
	if resp, _ := post(t, url, "text/plain", newIPPReq(opPrintJob, 9).body(pdf)); resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("a form post: %s", resp.Status)
	}
	if resp, _ := post(t, srv.URL+"/ipp/print/guess", "application/ipp", newIPPReq(opPrintJob, 10).body(pdf)); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a wrong path: %s", resp.Status)
	}
	if resp, _ := post(t, url, "application/ipp", []byte{2, 0, 0, 2, 0, 0, 0, 1, 1, 0x42, 0, 9}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a truncated request: %s", resp.Status)
	}
	if len(s.q.List()) != 1 {
		t.Fatal("a refused document was kept")
	}
}

// ---- the service ----

func TestServiceWatchGetDone(t *testing.T) {
	q := newQueue(t)
	setActive(q, true)
	t.Cleanup(func() { setActive(nil, false) })
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	updates := make(chan Status, 10)
	done := make(chan error, 1)
	go func() { done <- WatchJobs(ctx, client, func(s Status) { updates <- s }) }()
	next := func() Status {
		t.Helper()
		select {
		case s := <-updates:
			return s
		case err := <-done:
			t.Fatalf("watch ended: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("no update")
		}
		return Status{}
	}
	if s := next(); !s.Printer || len(s.Jobs) != 0 {
		t.Fatalf("first: %+v", s)
	}
	job, err := q.Add("Invoice", "bob", strings.NewReader(pdf))
	if err != nil {
		t.Fatal(err)
	}
	s := next()
	if !s.Printer || len(s.Jobs) != 1 || s.Jobs[0].ID != job.ID || s.Jobs[0].Title != "Invoice" {
		t.Fatalf("after printing: %+v", s)
	}
	var buf bytes.Buffer
	got, err := GetJob(ctx, client, job.ID, &buf)
	if err != nil || buf.String() != pdf || got.ID != job.ID {
		t.Fatalf("get: %+v %q %v", got, buf.String(), err)
	}
	if _, err := GetJob(ctx, client, strings.Repeat("0", 32), io.Discard); err == nil {
		t.Fatal("got an unknown document")
	}
	if err := DoneJob(ctx, client, job.ID); err != nil {
		t.Fatal(err)
	}
	if s := next(); len(s.Jobs) != 0 || !s.Printer {
		t.Fatalf("after done: %+v", s)
	}
	if err := DoneJob(ctx, client, job.ID); err == nil {
		t.Fatal("done twice")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("watch: %v", err)
	}
}

func TestServiceWithoutPrinter(t *testing.T) {
	setActive(nil, false)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan Status, 1)
	go WatchJobs(ctx, client, func(s Status) { got <- s })
	select {
	case s := <-got:
		if s.Printer || len(s.Jobs) != 0 {
			t.Fatalf("%+v", s)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no answer")
	}
}

func TestServiceRefusedOnGrant(t *testing.T) {
	setActive(newQueue(t), true)
	t.Cleanup(func() { setActive(nil, false) })
	client, host := peertest.Pair(t)
	grant.Attach(host, nil)
	if err := DoneJob(context.Background(), client, strings.Repeat("0", 32)); err == nil || !strings.Contains(err.Error(), "grant") {
		t.Errorf("done on a grant: %v", err)
	}
}

// ---- install ----

func TestInstallAndRemove(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("REMOHOP_CONFIG_DIR", dir)
	var calls [][]string
	fail := false
	lpadmin = func(_ context.Context, args ...string) error {
		calls = append(calls, args)
		if fail {
			return errTest
		}
		return nil
	}
	t.Cleanup(func() { lpadmin = lpadminCmd })
	env, out, errOut := testEnv()
	if code := runHostPrinter(context.Background(), env, []string{"install"}); code != 0 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	c, err := LoadConfig(dir)
	if err != nil || c == nil {
		t.Fatalf("config: %v %v", c, err)
	}
	if len(calls) != 1 || calls[0][0] != "-p" || calls[0][1] != PrinterName || !strings.Contains(strings.Join(calls[0], " "), "-v "+c.URI()) {
		t.Fatalf("lpadmin: %q", calls)
	}
	if !strings.Contains(out.String(), "Added the printer") {
		t.Fatalf("output: %s", out)
	}
	// Installing again keeps the address.
	runHostPrinter(context.Background(), env, []string{"install"})
	if c2, _ := LoadConfig(dir); *c2 != *c {
		t.Fatal("a second install changed the address")
	}
	out.Reset()
	runHostPrinter(context.Background(), env, []string{"status"})
	if !strings.Contains(out.String(), "is installed") || !strings.Contains(out.String(), "No documents") {
		t.Fatalf("status: %s", out)
	}
	fail = true
	errOut.Reset()
	if code := runHostPrinter(context.Background(), env, []string{"remove"}); code == 0 || !strings.Contains(errOut.String(), "sudo lpadmin -x RemoHop") {
		t.Fatalf("a failed remove: %d %s", code, errOut)
	}
	if c, _ := LoadConfig(dir); c == nil {
		t.Fatal("a failed remove forgot the printer")
	}
	fail = false
	if code := runHostPrinter(context.Background(), env, []string{"remove"}); code != 0 {
		t.Fatalf("remove: %d", code)
	}
	if c, _ := LoadConfig(dir); c != nil {
		t.Fatal("remove kept the configuration")
	}
}

func TestShellJoin(t *testing.T) {
	got := shellJoin([]string{"-p", "RemoHop", "-L", "Prints on the computer's", ""})
	if got != `-p RemoHop -L 'Prints on the computer'\''s' ''` {
		t.Fatal(got)
	}
}

// The host takes the printer up and down as its configuration comes and
// goes.
func TestHostFollowsConfig(t *testing.T) {
	dir := t.TempDir()
	q := newQueue(t)
	old := configPoll
	configPoll = 20 * time.Millisecond
	t.Cleanup(func() { configPoll = old })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); follow(ctx, dir, q, slog.New(slog.DiscardHandler)) }()
	defer func() { cancel(); <-done }()
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for start := time.Now(); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Since(start) > 10*time.Second {
				t.Fatal(what)
			}
		}
	}
	c, err := newConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := saveConfig(dir, c); err != nil {
		t.Fatal(err)
	}
	url := "http://127.0.0.1:" + itoa(c.Port) + c.Path()
	waitFor("the printer did not start", func() bool {
		_, installed := activeQueue()
		resp, err := http.Post(url, "application/ipp", bytes.NewReader(newIPPReq(opGetPrinterAttribute, 1).body("")))
		if err == nil {
			resp.Body.Close()
		}
		return installed && err == nil && resp.StatusCode == http.StatusOK
	})
	os.Remove(filepath.Join(dir, ConfigFile))
	waitFor("the printer did not stop", func() bool {
		_, installed := activeQueue()
		resp, err := http.Post(url, "application/ipp", bytes.NewReader(newIPPReq(opGetPrinterAttribute, 1).body("")))
		if err == nil {
			resp.Body.Close()
		}
		return !installed && err != nil
	})
}

var errTest = errors.New("lpadmin: Forbidden")

func testEnv() (*cli.Env, *bytes.Buffer, *bytes.Buffer) {
	var out, errOut bytes.Buffer
	return &cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut}, &out, &errOut
}

func itoa(n int) string { return strconv.Itoa(n) }
