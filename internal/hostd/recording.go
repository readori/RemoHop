package hostd

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Recordings that a service writes itself. A grant that records (its
// Record setting) has the output of its terminals and commands written as
// asciicast by the grant's guard (sessionGuard.Record). The remote desktop
// records the video it sends its viewer, which only it can write (an MP4
// of the encoded stream, never re-encoded); the host still decides whether
// the session is recorded, names the file, writes the audit log, tells the
// people at the computer (Notice) and tells the recording sinks, as it
// does for terminals.

// FileRecording is a recording that a service writes in a format of its
// own; see Session.StartRecording.
type FileRecording struct {
	// Path is where the recording's first file goes: absolute, in a
	// directory that exists and is its user's only (mode 0700), and not
	// there yet. The service creates it, readable by its owner only
	// (0600), and puts any further files of the same recording next to
	// it.
	Path string

	s       *Session
	info    Recording
	rel     string // Path, relative to the config directory, for the audit log
	started time.Time
	once    sync.Once
}

// StartRecording starts a recording of kind ("desktop") in the given
// format (FormatMP4), whose first file name ends in ext (".mp4"), if the
// session stands on a grant that records; otherwise, or when its
// directory cannot be made, it returns nil. title says what is recorded,
// for the audit log and the sinks.
//
// The file goes where the grant's terminal recordings go,
// recordings/GRANT/ in the config directory, named after the time (UTC),
// the kind, a number counting the host's recordings and the session's ID:
// 20261209T101500Z-desktop-7-session3.mp4. The host writes
// "grant-recording" to its audit log, as for terminals, and tells its
// front end (NoticeRecording). The service must call End when the
// recording ends, also when it could not create the file.
func (s *Session) StartRecording(kind, title, format, ext string) *FileRecording {
	if s == nil || s.host == nil || s.grant == "" {
		return nil
	}
	e, err := s.activeGrant()
	if err != nil || !e.g.Record {
		return nil
	}
	if !strings.HasPrefix(ext, ".") || strings.ContainsAny(ext, `/\`) {
		s.host.log.Warn("could not start a recording: bad file extension", "grant", s.grant, "ext", ext)
		return nil
	}
	s.host.mu.Lock()
	s.host.nextRecording++
	n := s.host.nextRecording
	s.host.mu.Unlock()
	now := time.Now()
	name := fmt.Sprintf("%s-%s-%d-session%d%s", now.UTC().Format("20060102T150405Z"), kind, n, s.id, ext)
	rel := filepath.Join(RecordingsDir, s.grant, name)
	path := filepath.Join(s.host.dir, rel)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		s.host.log.Warn("could not start a recording", "grant", s.grant, "kind", kind, "err", err)
		return nil
	}
	s.host.audit.add("grant-recording", s.fields("kind", kind, "title", title, "file", rel)...)
	s.Notify(NoticeRecording, true)
	return &FileRecording{Path: path, s: s, rel: rel, started: now,
		info: Recording{Dir: s.host.dir, Path: path, Grant: s.grant, Kind: kind, Title: title, Format: format}}
}

// End finishes the recording. files are the files written, in order (the
// first is Path; none if nothing was recorded); exit says why it ended
// ("the session ended", "recording stopped: size limit reached", ...).
// The host writes "grant-recording-end" to its audit log with the number
// of files, their total size and how long the recording ran, tells its
// front end the recording is over and, if a file was written, tells the
// recording sinks. Only the first call counts.
func (r *FileRecording) End(files []string, exit string) {
	if r == nil {
		return
	}
	r.once.Do(func() {
		s := r.s
		var size int64
		abs := make([]string, 0, len(files))
		for _, f := range files {
			if a, err := filepath.Abs(f); err == nil {
				f = a
			}
			abs = append(abs, f)
			if fi, err := os.Stat(f); err == nil {
				size += fi.Size()
			}
		}
		secs := strconv.FormatFloat(time.Since(r.started).Seconds(), 'f', 1, 64)
		s.host.audit.add("grant-recording-end", s.fields("kind", r.info.Kind, "file", r.rel,
			"files", strconv.Itoa(len(abs)), "bytes", strconv.FormatInt(size, 10), "seconds", secs, "exit", exit)...)
		s.Notify(NoticeRecording, false)
		if len(abs) == 0 {
			return
		}
		info := r.info
		info.Path, info.Files, info.Exit = abs[0], abs, exit
		notifyRecording(info)
	})
}
