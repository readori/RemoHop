package clip

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/readori/RemoHop/internal/grant"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/wire"
)

// Files on the clipboard.
//
// FilesService ("clip.files") puts files on the host's clipboard as files,
// so that a paste in the host's file manager copies them, and tells a
// client when files are copied there. It belongs to the "file" feature, not
// "clip": what it hands out are paths to the host's files, which the client
// then reads (or writes) with the file service. See
// docs/design/desktop-file-transfer.md.
//
// The opener's request is {"op": "stage"|"set"|"get"|"watch"}:
//
//   - stage: the host makes a new, empty folder for files the client is
//     about to upload and put on the clipboard, and answers {"dir"}.
//   - set: {"paths": [...]} absolute paths of existing files and folders
//     (at most MaxClipFiles); the host puts them on its clipboard and
//     answers {} or {"error"}.
//   - get: the host answers {"files": [...]} (none: an empty list).
//   - watch: the host answers {"ready": true} once it has read the
//     clipboard, then {"files": [...]} each time the list of files on it
//     changes (an empty list when files are no longer on it), until the
//     client closes the stream. What was on the clipboard before is not
//     reported, nor files in the staging folders (put there by a paste).
//
// An error is {"error"}; for watch it ends the stream.
const FilesService = "clip.files"

func init() {
	perm.Register(FilesService, perm.File)
	peer.Handle(FilesService, handleFiles)
}

// MaxClipFiles bounds the files of one set and of one listing.
const MaxClipFiles = 1000

// FileBoard is a clipboard that can hold a list of files.
type FileBoard interface {
	// ReadFiles returns the absolute paths of the files on the clipboard,
	// or ErrEmpty when it holds none.
	ReadFiles(ctx context.Context) ([]string, error)
	// WriteFiles puts paths on the clipboard as files, replacing what it
	// held.
	WriteFiles(ctx context.Context, paths []string) error
}

// ErrNoFileClipboard says the host's clipboard cannot hold files (xsel, or
// no clipboard tool that can).
var ErrNoFileClipboard = errors.New("the host's clipboard cannot hold files")

// HostFile is one file on the host's clipboard.
type HostFile struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	Dir  bool   `json:"dir,omitempty"`
}

type filesRequest struct {
	Op    string   `json:"op"`
	Paths []string `json:"paths,omitempty"`
}

type filesMessage struct {
	Error string     `json:"error,omitempty"`
	Dir   string     `json:"dir,omitempty"`
	Ready bool       `json:"ready,omitempty"`
	Files []HostFile `json:"files"`
}

const (
	filesStage = "stage"
	filesSet   = "set"
	filesGet   = "get"
	filesWatch = "watch"
)

// knobs are the service's timings and places, which tests change while
// host goroutines of earlier sessions may still read them.
//
// poll is how often watch reads the clipboard. Every read runs the
// clipboard helper (PowerShell on Windows), so it is slower than the text
// sync's; the console asks for it only while its Desktop tab shows.
//
// root is the folder the staging folders are made in ("": remohop-paste
// in the temporary directory), and maxAge how long one is kept: the files
// in it are what a paste on the host copies from.
var knobs = struct {
	sync.Mutex
	poll, maxAge time.Duration
	root         string
}{poll: 1500 * time.Millisecond, maxAge: 24 * time.Hour}

func filesPoll() time.Duration { knobs.Lock(); defer knobs.Unlock(); return knobs.poll }

func stageMaxAge() time.Duration { knobs.Lock(); defer knobs.Unlock(); return knobs.maxAge }

func stageRoot() string {
	knobs.Lock()
	defer knobs.Unlock()
	if knobs.root != "" {
		return knobs.root
	}
	return filepath.Join(os.TempDir(), "remohop-paste")
}

func handleFiles(ctx context.Context, conn *peer.Conn, s peer.Stream, raw json.RawMessage) error {
	var req filesRequest
	if err := peer.DecodeReq(raw, &req); err != nil {
		return wire.WriteJSON(s, filesMessage{Error: "bad request: " + err.Error()})
	}
	// The paths are not checked against a grant's roots; a session on a
	// grant has the Files tab, which is.
	if g := grant.Of(conn); g != nil {
		return wire.WriteJSON(s, filesMessage{Error: (&grant.Refusal{Grant: g.Name(), What: "files on the clipboard",
			Why: "a grant gives files through the file service only"}).Error()})
	}
	board := hostBoard(ctx)
	switch req.Op {
	case filesStage:
		s.SetDeadline(time.Now().Add(oneShotTimeout))
		dir, err := newStage()
		if err != nil {
			return wire.WriteJSON(s, filesMessage{Error: err.Error()})
		}
		return wire.WriteJSON(s, filesMessage{Dir: dir})
	case filesSet:
		s.SetDeadline(time.Now().Add(oneShotTimeout))
		if err := checkClipPaths(req.Paths); err != nil {
			return wire.WriteJSON(s, filesMessage{Error: err.Error()})
		}
		if err := writeFiles(ctx, board, req.Paths); err != nil {
			return wire.WriteJSON(s, filesMessage{Error: err.Error()})
		}
		slog.Debug("clip: files put on the clipboard", "peer", conn.RemoteID(), "files", len(req.Paths))
		return wire.WriteJSON(s, filesMessage{})
	case filesGet:
		s.SetDeadline(time.Now().Add(oneShotTimeout))
		paths, err := readFiles(ctx, board)
		if err != nil && !errors.Is(err, ErrEmpty) {
			return wire.WriteJSON(s, filesMessage{Error: err.Error()})
		}
		return wire.WriteJSON(s, filesMessage{Files: describeFiles(paths)})
	case filesWatch:
		return watchFiles(ctx, s, board)
	default:
		return wire.WriteJSON(s, filesMessage{Error: "unknown clip.files operation " + req.Op})
	}
}

func readFiles(ctx context.Context, b Board) ([]string, error) {
	fb, ok := b.(FileBoard)
	if !ok {
		return nil, ErrNoFileClipboard
	}
	return fb.ReadFiles(ctx)
}

func writeFiles(ctx context.Context, b Board, paths []string) error {
	fb, ok := b.(FileBoard)
	if !ok {
		return ErrNoFileClipboard
	}
	return fb.WriteFiles(ctx, paths)
}

// checkClipPaths accepts what set may put on the clipboard: a bounded
// number of absolute paths of things that exist, without control
// characters (a newline would split a text/uri-list).
func checkClipPaths(paths []string) error {
	if len(paths) == 0 {
		return errors.New("no files")
	}
	if len(paths) > MaxClipFiles {
		return fmt.Errorf("at most %d files at a time", MaxClipFiles)
	}
	for _, p := range paths {
		if !utf8.ValidString(p) || strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return errors.New("a path is not valid")
		}
		if !filepath.IsAbs(p) {
			return errors.New("paths must be absolute")
		}
		if _, err := os.Lstat(p); err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(p), errors.Unwrap(err))
		}
	}
	return nil
}

// describeFiles stats the files of a listing; those that cannot be read are
// left out.
func describeFiles(paths []string) []HostFile {
	out := []HostFile{}
	for _, p := range paths {
		if len(out) == MaxClipFiles {
			break
		}
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		f := HostFile{Path: p, Name: filepath.Base(p), Dir: fi.IsDir()}
		if !f.Dir {
			f.Size = fi.Size()
		}
		out = append(out, f)
	}
	return out
}

// newStage makes a new staging folder, and removes those older than
// stageMaxAge.
func newStage() (string, error) {
	root := stageRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("cannot make a folder for pasted files: %w", err)
	}
	if ents, err := os.ReadDir(root); err == nil {
		for _, e := range ents {
			if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > stageMaxAge() {
				os.RemoveAll(filepath.Join(root, e.Name()))
			}
		}
	}
	var b [6]byte
	rand.Read(b[:])
	dir := filepath.Join(root, time.Now().Format("20060102-150405")+"-"+hex.EncodeToString(b[:]))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", fmt.Errorf("cannot make a folder for pasted files: %w", err)
	}
	if err := shareStage(dir); err != nil {
		os.Remove(dir)
		return "", fmt.Errorf("cannot let the signed-in user read the folder for pasted files: %w", err)
	}
	return dir, nil
}

// staged reports whether every path is in a staging folder: files a paste
// put on the clipboard, which watch does not offer back.
func staged(paths []string) bool {
	root := stageRoot()
	for _, p := range paths {
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false
		}
	}
	return len(paths) > 0
}

func watchFiles(ctx context.Context, s peer.Stream, board Board) error {
	if _, ok := board.(FileBoard); !ok {
		return wire.WriteJSON(s, filesMessage{Error: ErrNoFileClipboard.Error()})
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The client ends the watch by closing its side.
	go func() {
		defer cancel()
		var m filesMessage
		for wire.ReadJSON(s, &m) == nil {
		}
	}()
	read := func() ([]string, error) {
		rctx, rcancel := context.WithTimeout(ctx, oneShotTimeout)
		defer rcancel()
		p, err := readFiles(rctx, board)
		if errors.Is(err, ErrEmpty) {
			return nil, nil
		}
		return p, err
	}
	last, err := read()
	if errors.Is(err, ErrNoFileClipboard) {
		return wire.WriteJSON(s, filesMessage{Error: err.Error()})
	}
	if err := wire.WriteJSON(s, filesMessage{Ready: true}); err != nil {
		return err
	}
	t := time.NewTicker(filesPoll())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		cur, err := read()
		if err != nil {
			if errors.Is(err, ErrNoFileClipboard) {
				return wire.WriteJSON(s, filesMessage{Error: err.Error()})
			}
			continue // a helper that failed once; try again
		}
		if slices.Equal(cur, last) {
			continue
		}
		last = cur
		if staged(cur) {
			continue
		}
		if err := wire.WriteJSON(s, filesMessage{Files: describeFiles(cur)}); err != nil {
			return err
		}
	}
}

// ---- client ----

func filesCall(ctx context.Context, conn *peer.Conn, req filesRequest) (filesMessage, error) {
	s, err := conn.Open(ctx, FilesService, req)
	if err != nil {
		return filesMessage{}, err
	}
	defer s.Close()
	stop := deadline(ctx, s)
	defer stop()
	var m filesMessage
	if err := wire.ReadJSON(s, &m); err != nil {
		return filesMessage{}, ctxErr(ctx, err)
	}
	if m.Error != "" {
		return m, errors.New("remote: " + m.Error)
	}
	return m, nil
}

// StageFiles asks the host for a new, empty folder to upload files into
// before SetFiles puts them on its clipboard.
func StageFiles(ctx context.Context, conn *peer.Conn) (string, error) {
	m, err := filesCall(ctx, conn, filesRequest{Op: filesStage})
	if err == nil && m.Dir == "" {
		err = errors.New("the host gave no folder")
	}
	return m.Dir, err
}

// SetFiles puts files of the host (absolute host paths) on the host's
// clipboard as files.
func SetFiles(ctx context.Context, conn *peer.Conn, paths []string) error {
	_, err := filesCall(ctx, conn, filesRequest{Op: filesSet, Paths: paths})
	return err
}

// GetFiles lists the files on the host's clipboard.
func GetFiles(ctx context.Context, conn *peer.Conn) ([]HostFile, error) {
	m, err := filesCall(ctx, conn, filesRequest{Op: filesGet})
	return m.Files, err
}

// WatchFiles calls fn with the files on the host's clipboard each time
// they change, until ctx ends (nil) or the watch fails. ready, if not nil,
// is called once the host has started watching.
func WatchFiles(ctx context.Context, conn *peer.Conn, ready func(), fn func([]HostFile)) error {
	s, err := conn.Open(ctx, FilesService, filesRequest{Op: filesWatch})
	if err != nil {
		return err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, s.Reset)
	defer stop()
	for {
		var m filesMessage
		if err := wire.ReadJSON(s, &m); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return ctxErr(ctx, err)
		}
		switch {
		case m.Error != "":
			return errors.New("remote: " + m.Error)
		case m.Ready:
			if ready != nil {
				ready()
			}
		default:
			fn(m.Files)
		}
	}
}
