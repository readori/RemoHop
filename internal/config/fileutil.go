package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// WriteFileAtomic replaces path with data so that a reader (or a crash) sees
// either the old or the new content, never a mix: the bytes go to a
// temporary file in the same directory, are synced, and are renamed over the
// target.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	fail := func(err error) error {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Chmod(perm); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return fail(err)
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := replaceFile(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// lockWait is how long Lock waits for another process to finish.
var lockWait = 5 * time.Second

// Lock takes a cross-process advisory lock guarding path, for the
// read-modify-write cycles on small state files that several remohop processes
// share (saved peers, pairing tokens). The lock is an operating-system file
// lock (flock, LockFileEx) on path+".lock": it is released by the system if
// the holder dies, so there is nothing stale to clean up, and the lock file
// itself is never deleted, because removing a file that another process
// has open or is about to open is exactly what does not work on Windows.
// Call the returned function to release.
func Lock(path string) (unlock func(), err error) {
	lockPath := path + ".lock"
	dir := filepath.Dir(lockPath)
	deadline := time.Now().Add(lockWait)
	for {
		unlock, busy, err := tryLock(lockPath)
		if err == nil && !busy {
			return unlock, nil
		}
		if errors.Is(err, fs.ErrPermission) {
			// Not being allowed into the directory is not "busy": say so
			// at once. "Access denied" on the lock file alone may be a
			// file an older version is deleting (Windows), which passes.
			if aerr := CheckAccess(dir); errors.Is(aerr, ErrNoAccess) {
				return nil, aerr
			}
			if !busy {
				return nil, &AccessError{Dir: dir, Err: err}
			}
		}
		if err != nil && !busy {
			return nil, err
		}
		if time.Now().After(deadline) {
			if errors.Is(err, fs.ErrPermission) {
				return nil, &AccessError{Dir: dir, Err: err}
			}
			return nil, fmt.Errorf("%s is %w", path, ErrLocked)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// ErrLocked means another process holds a lock (Lock).
var ErrLocked = errors.New("locked by another remohop process")

// ErrNoAccess means this account, with the rights it has now, may not use
// a directory RemoHop keeps its settings in (an *AccessError says which).
var ErrNoAccess = errors.New("no access to RemoHop's settings folder")

// AccessError is ErrNoAccess for one directory, with what to do about it.
type AccessError struct {
	Dir string
	Err error // the system's error
}

func (e *AccessError) Error() string {
	return fmt.Sprintf("RemoHop cannot use its settings folder %s with this account's current rights (%v); %s", e.Dir, e.Err, repairHint(e.Dir))
}

func (e *AccessError) Unwrap() []error { return []error{ErrNoAccess, e.Err} }

// CheckAccess reports, as an *AccessError, a directory this process may
// not create files in for lack of rights (CanWrite); any other failure
// is returned as it is.
func CheckAccess(dir string) error {
	err := CanWrite(dir)
	if err != nil && errors.Is(err, fs.ErrPermission) {
		return &AccessError{Dir: dir, Err: err}
	}
	return err
}

// RepairResult is what RepairAccess did.
type RepairResult struct {
	// Ran: this process is elevated and the directory is the user's own,
	// so it went through it.
	Ran bool
	// Fixed and Failed count the files and directories whose owner or
	// list it changed, and those it could not.
	Fixed, Failed int
	// Err is the first failure.
	Err error
}

// replaceFile renames tmp over path. On Windows a file cannot be replaced
// while any other handle to it is open without delete sharing (somebody
// reading it at this instant, an antivirus scanner), which shows up as a
// sharing violation or "access denied"; such collisions last milliseconds,
// so the rename is retried for a while there.
func replaceFile(tmp, path string) error {
	err := os.Rename(tmp, path)
	if err == nil || runtime.GOOS != "windows" {
		return err
	}
	for wait := 5 * time.Millisecond; wait < time.Second; wait *= 2 {
		time.Sleep(wait)
		if err = os.Rename(tmp, path); err == nil {
			return nil
		}
	}
	return err
}

// ReadFile is os.ReadFile made tolerant of the transient sharing
// violations described at replaceFile: on Windows a read that races a
// WriteFileAtomic rename over the same file can fail for a moment. A file
// that does not exist is reported at once.
func ReadFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err == nil || runtime.GOOS != "windows" || errors.Is(err, fs.ErrNotExist) {
		return b, err
	}
	for wait := 5 * time.Millisecond; wait < time.Second; wait *= 2 {
		time.Sleep(wait)
		if b, err = os.ReadFile(path); err == nil || errors.Is(err, fs.ErrNotExist) {
			return b, err
		}
	}
	return b, err
}

// Rename is os.Rename made tolerant of the transient sharing violations
// described at replaceFile; use it to rotate or replace files that other
// remohop processes may be reading.
func Rename(oldpath, newpath string) error { return replaceFile(oldpath, newpath) }

// Remove is os.Remove made tolerant of the transient sharing violations
// described at replaceFile: on Windows a file that another remohop process
// is reading at this instant cannot be deleted for a moment. A file that
// does not exist is reported at once.
func Remove(path string) error {
	err := os.Remove(path)
	if err == nil || runtime.GOOS != "windows" || errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for wait := 5 * time.Millisecond; wait < time.Second; wait *= 2 {
		time.Sleep(wait)
		if err = os.Remove(path); err == nil || errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return err
}

// CanWrite reports whether this process can create files and directories
// in dir, by creating (and removing) a directory with a file in it. It
// answers for this process's own token, which an access list read by eye
// may not (an administrator without elevation, say). The error says why
// not.
func CanWrite(dir string) error {
	probe, err := os.MkdirTemp(dir, ".write-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(probe)
	f, err := os.Create(filepath.Join(probe, "probe"))
	if err != nil {
		return err
	}
	return f.Close()
}
