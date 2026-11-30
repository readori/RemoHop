//go:build windows

package desktop

import (
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// removeSocketFile deletes a Unix socket's file, which on Windows is a
// reparse point. Deleting it like any file does that on a Windows that is
// in order, while its socket is bound too. On the test PC 761 it does not
// for the file a failed bind leaves under AppData ("can be neither opened
// nor deleted", one more at every start of the app). So where it fails,
// the other ways Windows has are tried: open the reparse point itself to
// be deleted when closed, then take the reparse point off the file and
// delete what is left. The error says what each of them got, for the log.
func removeSocketFile(path string) error {
	err := os.Remove(path)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	errs := []string{"delete: " + err.Error()}
	if err := winDeleteAtClose(path); err == nil {
		return nil
	} else {
		errs = append(errs, "delete at close: "+err.Error())
	}
	if err := winDropReparse(path); err != nil {
		errs = append(errs, "take the reparse point off: "+err.Error())
	} else if err := os.Remove(path); err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	} else {
		errs = append(errs, "delete without the reparse point: "+err.Error())
	}
	return errors.New(strings.Join(errs, "; "))
}

// winOpenReparse opens the reparse point at path itself, not what it
// stands for.
func winOpenReparse(path string, access, flags uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(p, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS|flags, 0)
}

// winDeleteAtClose deletes path by opening it with delete-on-close.
func winDeleteAtClose(path string) error {
	h, err := winOpenReparse(path, windows.DELETE, windows.FILE_FLAG_DELETE_ON_CLOSE)
	if err != nil {
		return err
	}
	windows.CloseHandle(h)
	if _, err := os.Lstat(path); err == nil {
		return errors.New("the file is still there")
	}
	return nil
}

// winDropReparse takes the reparse point off the file at path, which then
// is an ordinary empty file.
func winDropReparse(path string) error {
	h, err := winOpenReparse(path, windows.FILE_WRITE_ATTRIBUTES, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	// The tag to delete must be the file's: a Unix socket's, unless the
	// file says otherwise.
	const afUnix = 0x80000023 // IO_REPARSE_TAG_AF_UNIX
	tag := uint32(afUnix)
	buf := make([]byte, 16<<10)
	var n uint32
	if err := windows.DeviceIoControl(h, windows.FSCTL_GET_REPARSE_POINT, nil, 0, &buf[0], uint32(len(buf)), &n, nil); err == nil && n >= 4 {
		tag = binary.LittleEndian.Uint32(buf)
	}
	// REPARSE_DATA_BUFFER's header alone: the tag, no data.
	var hdr [8]byte
	binary.LittleEndian.PutUint32(hdr[:], tag)
	return windows.DeviceIoControl(h, windows.FSCTL_DELETE_REPARSE_POINT, &hdr[0], uint32(len(hdr)), nil, 0, &n, nil)
}
