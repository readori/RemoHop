package printq

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Job is a document printed on the host, waiting for a viewer to take it.
type Job struct {
	ID    string    `json:"id"`
	Title string    `json:"title"`
	User  string    `json:"user,omitempty"`
	Size  int64     `json:"size"`
	Time  time.Time `json:"time"`
}

// Limits of the queue.
const (
	MaxJobSize = 100 << 20
	MaxJobs    = 20
	// jobMaxAge is how long a job no viewer took is kept.
	jobMaxAge = 3 * 24 * time.Hour
)

var (
	errQueueFull = errors.New("too many documents are waiting: take or remove some first")
	errTooLarge  = fmt.Errorf("the document is larger than %d MB", MaxJobSize>>20)
	errNoJob     = errors.New("no such document")
)

// Queue keeps print jobs in a folder: ID.pdf, the document, and ID.json,
// its Job.
type Queue struct {
	dir string

	mu      sync.Mutex
	changed chan struct{} // closed and replaced on each change
}

// OpenQueue opens (making it if needed) the queue in dir.
func OpenQueue(dir string) (*Queue, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	q := &Queue{dir: dir, changed: make(chan struct{})}
	q.expire()
	return q, nil
}

// Changed returns a channel that is closed at the next change.
func (q *Queue) Changed() <-chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.changed
}

func (q *Queue) notify() {
	close(q.changed)
	q.changed = make(chan struct{})
}

func validID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// cleanTitle makes a document's title safe to show and to use in a file
// name's stead: one line of printable text, not too long.
func cleanTitle(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "?")
	}
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == ' ' || r == ' ' ||
			(r >= '‪' && r <= '‮') || (r >= '⁦' && r <= '⁩') {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "")
	}
	if s == "" {
		s = "Document"
	}
	return s
}

// Add stores a document read from r. Only PDF documents are taken.
func (q *Queue) Add(title, user string, r io.Reader) (Job, error) {
	q.mu.Lock()
	n := len(q.listLocked())
	q.mu.Unlock()
	if n >= MaxJobs {
		return Job{}, errQueueFull
	}
	var b [16]byte
	rand.Read(b[:])
	job := Job{ID: hex.EncodeToString(b[:]), Title: cleanTitle(title), Time: time.Now().UTC().Truncate(time.Second)}
	if user != "" {
		job.User = cleanTitle(user)
	}
	tmp, err := os.CreateTemp(q.dir, ".job-*")
	if err != nil {
		return Job{}, err
	}
	defer os.Remove(tmp.Name())
	nw, err := io.Copy(tmp, io.LimitReader(r, MaxJobSize+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Job{}, err
	}
	if nw > MaxJobSize {
		return Job{}, errTooLarge
	}
	if !isPDF(tmp.Name()) {
		return Job{}, errNotPDF
	}
	job.Size = nw
	meta, _ := json.Marshal(job)
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := os.WriteFile(filepath.Join(q.dir, job.ID+".json"), meta, 0o600); err != nil {
		return Job{}, err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(q.dir, job.ID+".pdf")); err != nil {
		os.Remove(filepath.Join(q.dir, job.ID+".json"))
		return Job{}, err
	}
	q.notify()
	return job, nil
}

var errNotPDF = errors.New("only PDF documents can be printed")

func isPDF(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var b [1024]byte
	n, _ := io.ReadFull(f, b[:])
	// A PDF may have bytes before its header (RFC 8118 says within 1024).
	return strings.Contains(string(b[:n]), "%PDF-")
}

// List returns the waiting jobs, oldest first.
func (q *Queue) List() []Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.listLocked()
}

func (q *Queue) listLocked() []Job {
	ents, _ := os.ReadDir(q.dir)
	jobs := []Job{}
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !validID(id) {
			continue
		}
		j, err := q.readJob(id)
		if err != nil {
			continue
		}
		jobs = append(jobs, j)
	}
	slices.SortFunc(jobs, func(a, b Job) int {
		if c := a.Time.Compare(b.Time); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return jobs
}

func (q *Queue) readJob(id string) (Job, error) {
	raw, err := os.ReadFile(filepath.Join(q.dir, id+".json"))
	if err != nil {
		return Job{}, err
	}
	var j Job
	if err := json.Unmarshal(raw, &j); err != nil || j.ID != id {
		return Job{}, errNoJob
	}
	fi, err := os.Stat(filepath.Join(q.dir, id+".pdf"))
	if err != nil {
		return Job{}, err
	}
	j.Size = fi.Size()
	return j, nil
}

// Open opens a job's document.
func (q *Queue) Open(id string) (Job, *os.File, error) {
	if !validID(id) {
		return Job{}, nil, errNoJob
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	j, err := q.readJob(id)
	if err != nil {
		return Job{}, nil, errNoJob
	}
	f, err := os.Open(filepath.Join(q.dir, id+".pdf"))
	if err != nil {
		return Job{}, nil, errNoJob
	}
	return j, f, nil
}

// Remove deletes a job.
func (q *Queue) Remove(id string) error {
	if !validID(id) {
		return errNoJob
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	err := os.Remove(filepath.Join(q.dir, id+".json"))
	os.Remove(filepath.Join(q.dir, id+".pdf"))
	if err != nil {
		return errNoJob
	}
	q.notify()
	return nil
}

// expire removes jobs older than jobMaxAge and files left by a crash.
func (q *Queue) expire() {
	q.mu.Lock()
	defer q.mu.Unlock()
	ents, _ := os.ReadDir(q.dir)
	removed := false
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		age := time.Since(fi.ModTime())
		if age < jobMaxAge && !(strings.HasPrefix(e.Name(), ".job-") && age > time.Hour) {
			continue
		}
		os.Remove(filepath.Join(q.dir, e.Name()))
		removed = true
	}
	// A document without its description, or the other way round.
	for _, e := range ents {
		id, ext, _ := strings.Cut(e.Name(), ".")
		if !validID(id) {
			continue
		}
		other := ".pdf"
		if ext == "pdf" {
			other = ".json"
		}
		if _, err := os.Stat(filepath.Join(q.dir, id+other)); os.IsNotExist(err) {
			os.Remove(filepath.Join(q.dir, e.Name()))
			removed = true
		}
	}
	if removed {
		q.notify()
	}
}
