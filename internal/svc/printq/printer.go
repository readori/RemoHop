package printq

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
)

// The host's printer.
//
// `remohop host printer install` adds a printer named RemoHop to the
// computer's printing system (CUPS), which sends what is printed on it to
// a small IPP server the host runs on the loopback address. The document
// then waits in the host's print queue (a folder in its config directory)
// until a viewer takes it with the print service and prints, saves or
// opens it on their own computer.

// ConfigFile, in the host's config directory, says that the printer is
// installed and where its IPP server listens.
const ConfigFile = "printer.json"

// QueueDir, in the host's config directory, holds the documents.
const QueueDir = "print-jobs"

// PrinterName is the printer's name in CUPS.
const PrinterName = "RemoHop"

// Config is the printer's configuration.
type Config struct {
	// Port is the IPP server's TCP port on 127.0.0.1.
	Port int `json:"port"`
	// Token is the secret part of the printer's address, so that a web page
	// cannot guess it. It is not hidden from the computer's other users:
	// `lpstat -v` shows it.
	Token string `json:"token"`
}

// Path is the IPP server's path for the printer.
func (c Config) Path() string { return "/ipp/print/" + c.Token }

// URI is the printer's address, which CUPS sends documents to.
func (c Config) URI() string {
	return "ipp://127.0.0.1:" + strconv.Itoa(c.Port) + c.Path()
}

// LoadConfig reads the printer's configuration from the config directory
// dir; nil when the printer is not installed.
func LoadConfig(dir string) (*Config, error) {
	raw, err := os.ReadFile(filepath.Join(dir, ConfigFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil || c.Port <= 0 || c.Port > 65535 || len(c.Token) != 32 {
		return nil, fmt.Errorf("%s is not valid", ConfigFile)
	}
	return &c, nil
}

// newConfig picks a free port and a token.
func newConfig() (Config, error) {
	var b [16]byte
	rand.Read(b[:])
	c := Config{Token: hex.EncodeToString(b[:])}
	// Not an ephemeral port: the system could hand it to an outgoing
	// connection while the host is not running.
	for range 50 {
		var n [2]byte
		rand.Read(n[:])
		port := 20000 + int(binary.BigEndian.Uint16(n[:]))%10000
		ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			continue
		}
		ln.Close()
		c.Port = port
		return c, nil
	}
	return Config{}, errors.New("no free port for the printer")
}

func saveConfig(dir string, c Config) error {
	raw, _ := json.Marshal(c)
	return os.WriteFile(filepath.Join(dir, ConfigFile), raw, 0o600)
}

// The queue the print service serves: the one of the host running in this
// process, nil while none runs.
var active struct {
	sync.Mutex
	q         *Queue
	installed bool
}

func setActive(q *Queue, installed bool) {
	active.Lock()
	defer active.Unlock()
	active.q, active.installed = q, installed
}

func activeQueue() (*Queue, bool) {
	active.Lock()
	defer active.Unlock()
	return active.q, active.installed
}

// configPoll is how often the host looks for a change of ConfigFile.
var configPoll = 3 * time.Second

// runPrinter runs beside a host: it keeps the print queue, and the IPP
// server while the printer is installed.
func runPrinter(ctx context.Context, h *hostd.Host) {
	q, err := OpenQueue(filepath.Join(h.Dir(), QueueDir))
	if err != nil {
		h.Logger().Warn("print: no queue", "err", err)
		return
	}
	follow(ctx, h.Dir(), q, h.Logger())
}

// follow serves q, and runs the printer while the configuration in dir
// says it is installed, until ctx ends.
func follow(ctx context.Context, dir string, q *Queue, log *slog.Logger) {
	setActive(q, false)
	defer setActive(nil, false)
	var (
		cur    *Config
		stop   func()
		failed bool // the last start of the printer failed
	)
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	t := time.NewTicker(configPoll)
	defer t.Stop()
	lastExpire := time.Now()
	for {
		c, err := LoadConfig(dir)
		if err != nil {
			log.Warn("print: printer configuration", "err", err)
		}
		if (c == nil) != (cur == nil) || (c != nil && *c != *cur) {
			if stop != nil {
				stop()
				stop = nil
			}
			cur = c
			failed = false
			setActive(q, c != nil)
		}
		// Started here, and again after a failure: the port may be held a
		// moment by `remohop host printer install`, which answers the
		// printing system itself while it adds the printer (Windows).
		if cur != nil && stop == nil {
			stop, err = serveIPP(cur, q, log)
			if err != nil && !failed {
				log.Warn("print: cannot start the printer", "port", cur.Port, "err", err)
			}
			failed = err != nil
		}
		if time.Since(lastExpire) > time.Hour {
			q.expire()
			lastExpire = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ippTrace, when set (by the tests), sees each IPP request of the printers
// started from then on.
var ippTrace func(*http.Request, *ippMessage)

func serveIPP(c *Config, q *Queue, log *slog.Logger) (stop func(), err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(c.Port))
	if err != nil {
		return nil, err
	}
	srv := &http.Server{
		Handler:           &ippServer{q: q, path: c.Path(), start: time.Now(), log: log, trace: ippTrace},
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       time.Minute,
	}
	go srv.Serve(ln)
	log.Info("print: printer ready", "port", c.Port)
	return func() { srv.Close() }, nil
}

// ippServer is the printer's IPP server.
type ippServer struct {
	q     *Queue
	path  string
	start time.Time
	log   *slog.Logger
	trace func(*http.Request, *ippMessage) // the tests' view of the requests, or nil

	mu    sync.Mutex
	jobID int32 // the last job's IPP job-id
}

func (s *ippServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != s.path {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "IPP only", http.StatusMethodNotAllowed)
		return
	}
	// A web page cannot send this type without asking first, which this
	// server never allows.
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/ipp" {
		http.Error(w, "IPP only", http.StatusUnsupportedMediaType)
		return
	}
	body := bufio.NewReader(r.Body)
	req, err := readMessage(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if s.trace != nil {
		s.trace(r, req)
	}
	resp := s.handle(req, body, "ipp://"+r.Host+s.path)
	w.Header().Set("Content-Type", "application/ipp")
	w.Write(resp.bytes())
}

func (s *ippServer) handle(req *ippMessage, doc io.Reader, uri string) *response {
	if req.major != 1 && req.major != 2 {
		return newResponse(req, statusVersionUnsupported)
	}
	switch req.code {
	case opGetPrinterAttribute:
		r := newResponse(req, statusOK)
		r.begin(tagPrinter)
		s.printerAttrs(r, uri)
		return r
	case opValidateJob:
		if !formatOK(req) {
			return refuse(req, statusDocumentFormat, errNotPDF.Error())
		}
		return newResponse(req, statusOK)
	case opPrintJob:
		if !formatOK(req) {
			return refuse(req, statusDocumentFormat, errNotPDF.Error())
		}
		title, _ := req.get("job-name")
		title = cupsJobPrefix.ReplaceAllString(title, "")
		user, _ := req.get("requesting-user-name")
		job, err := s.q.Add(title, user, doc)
		switch {
		case errors.Is(err, errNotPDF):
			return refuse(req, statusDocumentFormat, err.Error())
		case errors.Is(err, errTooLarge):
			return refuse(req, statusRequestTooLarge, err.Error())
		case errors.Is(err, errQueueFull):
			return refuse(req, statusBusy, err.Error())
		case err != nil:
			s.log.Warn("print: cannot keep a document", "err", err)
			return refuse(req, statusInternalError, "the document could not be kept")
		}
		s.log.Info("print: document waiting for a viewer", "size", job.Size)
		s.mu.Lock()
		s.jobID++
		id := s.jobID
		s.mu.Unlock()
		r := newResponse(req, statusOK)
		r.begin(tagJob)
		jobAttrs(r, uri, id)
		return r
	case opGetJobAttributes:
		id, ok := req.getInt("job-id")
		s.mu.Lock()
		known := ok && id > 0 && id <= s.jobID
		s.mu.Unlock()
		if !known {
			return refuse(req, statusNotFound, "no such job")
		}
		r := newResponse(req, statusOK)
		r.begin(tagJob)
		jobAttrs(r, uri, id)
		return r
	case opGetJobs, opCancelJob:
		// Every job is done as soon as it arrives: the printer holds none.
		return newResponse(req, statusOK)
	}
	return newResponse(req, statusOperationUnsupported)
}

// cupsJobPrefix is what the CUPS ipp backend puts before a job's title:
// its own job number.
var cupsJobPrefix = regexp.MustCompile(`^[0-9]+ - `)

func refuse(req *ippMessage, status uint16, msg string) *response {
	r := newResponse(req, status)
	r.message(msg)
	return r
}

func formatOK(req *ippMessage) bool {
	f, ok := req.get("document-format")
	return !ok || f == "application/pdf" || f == "application/octet-stream"
}

func jobAttrs(r *response, uri string, id int32) {
	r.str(tagURI, "job-uri", uri+"/"+strconv.Itoa(int(id)))
	r.ints(tagInteger, "job-id", id)
	r.ints(tagEnum, "job-state", 9) // completed
	r.str(tagKeyword, "job-state-reasons", "job-completed-successfully")
	r.str(tagURI, "job-printer-uri", uri)
}

func (s *ippServer) printerAttrs(r *response, uri string) {
	r.str(tagURI, "printer-uri-supported", uri)
	r.str(tagKeyword, "uri-authentication-supported", "none")
	r.str(tagKeyword, "uri-security-supported", "none")
	r.str(tagName, "printer-name", PrinterName)
	r.str(tagText, "printer-info", printerInfo)
	r.str(tagText, "printer-make-and-model", "RemoHop")
	r.ints(tagEnum, "printer-state", 3) // idle
	r.str(tagKeyword, "printer-state-reasons", "none")
	r.boolean("printer-is-accepting-jobs", true)
	r.ints(tagInteger, "printer-up-time", int32(time.Since(s.start)/time.Second)+1)
	r.ints(tagInteger, "queued-job-count", 0)
	r.str(tagKeyword, "ipp-versions-supported", "1.0", "1.1", "2.0")
	r.ints(tagEnum, "operations-supported", opPrintJob, opValidateJob, opCancelJob, opGetJobAttributes, opGetJobs, opGetPrinterAttribute)
	r.str(tagCharset, "charset-configured", "utf-8")
	r.str(tagCharset, "charset-supported", "utf-8")
	r.str(tagLanguage, "natural-language-configured", "en")
	r.str(tagLanguage, "generated-natural-language-supported", "en")
	r.str(tagMIME, "document-format-default", "application/pdf")
	r.str(tagMIME, "document-format-supported", "application/pdf", "application/octet-stream")
	r.str(tagKeyword, "pdl-override-supported", "not-attempted")
	r.str(tagKeyword, "compression-supported", "none")
	r.boolean("color-supported", true)
	r.boolean("multiple-document-jobs-supported", false)
}
