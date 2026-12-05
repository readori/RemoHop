//go:build windows

package service

import (
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// adminOnlyLocation reports whether the binary at path lies where only
// administrators can change it, so that the service, which runs as
// LocalSystem, may run it where it is instead of a copy in serviceExeDir.
// Both must hold:
//
//   - by path, it is under Program Files or the Windows directory
//     (underAdminRoot);
//   - on disk, neither the file nor any directory on its way down lets
//     anyone but SYSTEM, Administrators or TrustedInstaller change it
//     (adminOnlyOnDisk). The Windows directory has folders every user may
//     write to, C:\Windows\Temp among them: a binary there would have let
//     a standard user put a DLL next to a program LocalSystem runs.
//
// Anything else is copied, which is always safe.
func adminOnlyLocation(path string) bool {
	return underAdminRoot(path) && adminOnlyOnDisk(path)
}

// underAdminRoot reports whether path is under Program Files or the
// Windows directory, which only administrators can change by default.
func underAdminRoot(path string) bool {
	p := strings.ToLower(filepath.Clean(path))
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "ProgramW6432", "SystemRoot"} {
		if d := os.Getenv(env); d != "" && strings.HasPrefix(p, strings.ToLower(filepath.Clean(d))+`\`) {
			return true
		}
	}
	return false
}

// Rights that let an account change what a file holds, or replace it.
const (
	// Any object: delete or rename it, change its list or its owner.
	replaceRights = windows.DELETE | windows.WRITE_DAC | windows.WRITE_OWNER | windows.GENERIC_ALL | windows.GENERIC_WRITE
	// A directory: delete or rename what is in it.
	fileDeleteChild = 0x40
	// The file itself and its directory: write the file; add files and
	// folders to the directory (FILE_WRITE_DATA and FILE_ADD_FILE are the
	// same bit, as are FILE_APPEND_DATA and FILE_ADD_SUBDIRECTORY);
	// change extended attributes.
	writeRights = replaceRights | windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_EA | fileDeleteChild
)

// adminOnlyOnDisk reports whether only trusted accounts (trustedSID) may
// change the file at path or what leads to it: the file and the directory
// it is in may give no one else any write right (writeRights), and no
// directory above them, up to but not including the volume's root, may let
// anyone else delete, rename or re-list itself or what is in it. The path
// is first resolved (junctions and symbolic links followed), and what is
// checked is where the file really is. Whatever cannot be read counts as
// not admin-only.
func adminOnlyOnDisk(path string) bool {
	final, err := finalPathOf(path)
	if err != nil {
		return false
	}
	vol := filepath.VolumeName(final) + `\`
	for p, i := final, 0; ; p, i = filepath.Dir(p), i+1 {
		if strings.EqualFold(p, vol) || p == filepath.Dir(p) {
			return i > 1 // the file and its directory were checked
		}
		mask := windows.ACCESS_MASK(replaceRights | fileDeleteChild)
		if i < 2 {
			mask = writeRights
		}
		if !onlyTrustedMay(p, mask) {
			return false
		}
	}
}

// onlyTrustedMay reports whether the owner of path is a trusted account
// (an owner may always change the list) and its list allows no one else
// any of mask on the object itself.
func onlyTrustedMay(path string, mask windows.ACCESS_MASK) bool {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	return sdOnlyTrusted(sd, mask)
}

// sdOnlyTrusted is onlyTrustedMay for a security descriptor.
func sdOnlyTrusted(sd *windows.SECURITY_DESCRIPTOR, mask windows.ACCESS_MASK) bool {
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !trustedSID(owner) {
		return false
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return false // no list: everyone may do anything
	}
	for i := uint16(0); i < dacl.AceCount; i++ {
		var a *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(i), &a); err != nil {
			return false
		}
		switch a.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue // only narrows what others may do
		case windows.ACCESS_ALLOWED_ACE_TYPE:
		default:
			// Object and callback entries: not read here, so not trusted.
			if a.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
				continue
			}
			return false
		}
		if a.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || a.Mask&mask == 0 {
			continue
		}
		if !trustedSID((*windows.SID)(unsafe.Pointer(&a.SidStart))) {
			return false
		}
	}
	return true
}

// trustedSID reports whether sid is an account only administrators
// control: SYSTEM, Administrators, TrustedInstaller; or CREATOR OWNER and
// OWNER RIGHTS, which stand for the owner (checked on its own).
func trustedSID(sid *windows.SID) bool {
	switch sid.String() {
	case "S-1-5-18", // SYSTEM
		"S-1-5-32-544", // Administrators
		"S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464", // TrustedInstaller
		"S-1-3-0", // CREATOR OWNER
		"S-1-3-4": // OWNER RIGHTS
		return true
	}
	return false
}

// finalPathOf is path with every junction and symbolic link resolved
// (GetFinalPathNameByHandle), without the \\?\ prefix.
func finalPathOf(path string) (string, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(p, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if int(n) < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]uint16, n+1)
	}
	s := windows.UTF16ToString(buf)
	if strings.HasPrefix(s, `\\?\UNC\`) {
		return `\\` + s[len(`\\?\UNC\`):], nil
	}
	return strings.TrimPrefix(s, `\\?\`), nil
}
