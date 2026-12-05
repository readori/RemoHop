//go:build windows

package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileAllAccess is FILE_ALL_ACCESS: every right on a file or directory.
// Each account MakePrivate lets in gets it, as a specific right rather
// than GENERIC_ALL, so the list holds what it means (icacls shows "F")
// and reads back as it was written.
const fileAllAccess = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1ff

// privateInherit makes an entry apply to the directory itself and be
// inherited by every file and directory created in it.
const privateInherit = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE

// privateSIDs are the only accounts allowed into the private directory
// dir: the user running this process, the system and the Administrators
// group (which could take ownership anyway). own reports whether dir is
// the user's own (see ownDir), which MakePrivate also gives to the user.
//
// The user's own SID is what keeps the user's own directory usable: it is
// in every token of that user, elevated or not. The Administrators entry
// is not enough on its own: in the token of an administrator running
// without elevation (UAC's filtered token, or a scheduled task with the
// "Limited" run level, also for the built-in Administrator) that group is
// "deny only" and matches no allow entry. A list without the user would
// lock that same person out of their own settings, and out of the web
// view's data under them (WebView2 then cannot start).
//
// The user is left out only when this process runs elevated and dir is
// not the user's own: a machine-wide directory such as the Windows
// service's state under %ProgramData%, written by an administrator step.
// Letting the administrator's own account in there would let every
// program that account runs without elevation in too, and so change what
// the service, running as LocalSystem, reads and runs.
func privateSIDs(obj *object) (sids []*windows.SID, own bool, err error) {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, false, err
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return nil, false, err
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return nil, false, err
	}
	elevated := token.IsElevated()
	profile, _ := token.GetUserProfileDirectory()
	own = ownDir(obj.final, elevated, resolvePath(profile), envUserDirs(), machineDirs())
	if own && elevated && reparseBelow(obj.path, profile) {
		own = false
	}
	if elevated && !own {
		return []*windows.SID{system, admins}, false, nil
	}
	return []*windows.SID{user.User.Sid, system, admins}, own, nil
}

// object is a file or directory opened to read or change its access
// list: path as given, and final, the path of what it is, with every
// junction and symbolic link on the way resolved. The checks run on
// final and the list is set through h, on that same object, so a link
// swapped in after the checks changes nothing.
type object struct {
	path, final string
	h           windows.Handle
}

// openObject opens path for reading its access list and, if this process
// may, changing it and its owner.
func openObject(path string) (*object, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	var h windows.Handle
	for _, access := range []uint32{
		windows.READ_CONTROL | windows.WRITE_DAC | windows.WRITE_OWNER,
		windows.READ_CONTROL | windows.WRITE_DAC,
		windows.READ_CONTROL,
	} {
		h, err = windows.CreateFile(p, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err == nil {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	final, err := finalPath(h)
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return &object{path: path, final: final, h: h}, nil
}

func (o *object) close() { windows.CloseHandle(o.h) }

// finalPath is the path of the file or directory h is open on, as
// Windows resolves it (GetFinalPathNameByHandle), without the \\?\ prefix.
func finalPath(h windows.Handle) (string, error) {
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
	p := windows.UTF16ToString(buf)
	switch {
	case strings.HasPrefix(p, `\\?\UNC\`):
		p = `\\` + p[len(`\\?\UNC\`):]
	case strings.HasPrefix(p, `\\?\`):
		p = p[len(`\\?\`):]
	}
	return p, nil
}

// resolvePath is path's final path, or path itself if it cannot be
// opened.
func resolvePath(path string) string {
	if path == "" {
		return ""
	}
	o, err := openObject(path)
	if err != nil {
		return path
	}
	defer o.close()
	return o.final
}

// longPath is path with no short (8.3) names in it, as far as it exists:
// a part that does not exist is kept as it is.
func longPath(path string) string {
	if path == "" {
		return path
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return path
	}
	buf := make([]uint16, windows.MAX_PATH)
	n, err := windows.GetLongPathName(p, &buf[0], uint32(len(buf)))
	if err == nil && n > 0 && int(n) < len(buf) {
		return windows.UTF16ToString(buf[:n])
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	return filepath.Join(longPath(parent), filepath.Base(path))
}

// reparseBelow reports whether path, or a directory above it inside
// profile, is a reparse point (a junction or a symbolic link). An
// elevated process does not count such a directory as the user's own
// even when it resolves into the profile: the user could make it point
// elsewhere at any time.
func reparseBelow(path, profile string) bool {
	path, profile = longPath(path), longPath(profile) // not short (8.3) names, to compare
	for p := filepath.Clean(path); inProfile(p, profile) && !inProfile(profile, p); p = filepath.Dir(p) {
		u, err := windows.UTF16PtrFromString(p)
		if err != nil {
			return true
		}
		attrs, err := windows.GetFileAttributes(u) // of the link itself, not what it points at
		if err != nil || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return true
		}
	}
	return false
}

// ownDir reports whether dir (a final path: links resolved, see object)
// belongs to the user running this process:
// whether it is inside profile (the token's profile directory) or, for a
// process without elevation, inside one of envDirs (the profile and the
// application data folders as the environment names them, which may be
// redirected out of the profile). Nothing inside machine (%ProgramData%,
// where the service keeps its state) is ever the user's.
//
// An elevated process trusts only the token's profile directory, which
// Windows keeps in HKLM: a program running without elevation as the same
// user can change the environment an elevated step inherits (through
// HKCU\Environment) and the user's shell folders, and so could point
// %APPDATA% at a machine-wide directory and have that step hand it over.
// The cost: application data redirected out of the profile is not "own"
// to an elevated run, which sets SYSTEM and Administrators only there.
// A run without elevation is then locked out, and an elevated run does
// not repair it either (it is not "own" to that run): an administrator
// has to give it back by hand (icacls /grant, or deleting the directory).
func ownDir(dir string, elevated bool, profile string, envDirs, machine []string) bool {
	for _, m := range machine {
		if inProfile(dir, m) {
			return false
		}
	}
	if inProfile(dir, profile) {
		return true
	}
	if elevated {
		return false
	}
	for _, p := range envDirs {
		if inProfile(dir, p) {
			return true
		}
	}
	return false
}

// envUserDirs are the user's directories as the environment names them.
func envUserDirs() []string {
	return []string{os.Getenv("USERPROFILE"), os.Getenv("APPDATA"), os.Getenv("LOCALAPPDATA")}
}

// machineDirs are machine-wide directories that are never a user's own:
// %ProgramData% as Windows has it (HKLM), as the environment names it,
// and the default.
func machineDirs() []string {
	dirs := []string{os.Getenv("ProgramData"), `C:\ProgramData`}
	if p, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0); err == nil {
		dirs = append(dirs, p)
	}
	return dirs
}

// privateEntries is the access list MakePrivate sets: full access for
// each of sids, on the directory and inherited by everything in it.
func privateEntries(sids []*windows.SID) []windows.EXPLICIT_ACCESS {
	entries := make([]windows.EXPLICIT_ACCESS, 0, len(sids))
	for _, sid := range sids {
		entries = append(entries, windows.EXPLICIT_ACCESS{
			AccessPermissions: fileAllAccess,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       privateInherit,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		})
	}
	return entries
}

// MakePrivate restricts dir, and everything created in it from now on, to
// the current user (plus SYSTEM and Administrators; see privateSIDs for when
// the user is left out).
//
// Windows has no permission bits; who may read a file is decided by its
// access-control list, which a new file inherits from its directory. The
// default config directory under %AppData% inherits a user-only list from
// the profile, but a directory elsewhere does not: under %ProgramData%,
// where a service instance keeps its state, new directories are readable
// by every user of the machine. So the list is set explicitly, protected
// from inheritance from above and inheritable downwards, wherever key
// material is about to be stored.
//
// A directory of the user's own is also given to the user as its owner
// (one created by an elevated run belongs to Administrators), and when an
// elevated run rewrites its list, so is everything inside that belongs to
// Administrators (repairTree). That keeps the person's files theirs, but
// it does not let a run without elevation repair a broken list by itself:
// the owner's implicit right to change the list (READ_CONTROL and
// WRITE_DAC) did not apply to the built-in Administrator's filtered token
// on Windows 11 (a directory the user owned, listing only SYSTEM and
// Administrators, refused WRITE_DAC). A list that locks the user out is
// repaired by one elevated run, which finds the directory "own" (it is in
// the token's profile), sets the list and owner, and so lets Windows pass
// the user's entry on to everything inside. An explicit OWNER RIGHTS entry
// (S-1-3-4) is not added: it matches the same owner test, so it would
// most likely be refused the same way, and it was not tried on hardware.
//
// A directory whose list is already the one MakePrivate sets is left
// alone: setting it again would walk everything inside (Windows passes
// inherited entries on to existing files), the web view's cache included.
func MakePrivate(dir string) error {
	obj, err := openObject(dir)
	if err != nil {
		return err
	}
	defer obj.close()
	sids, own, err := privateSIDs(obj)
	if err != nil {
		return err
	}
	var owner *windows.SID
	if own {
		owner = sids[0]
	}
	if hasPrivateACL(obj.h, sids, owner) {
		return nil
	}
	acl, err := windows.ACLFromEntries(privateEntries(sids), nil)
	if err != nil {
		return err
	}
	info := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if owner != nil {
		err := windows.SetSecurityInfo(obj.h, windows.SE_FILE_OBJECT, info|windows.OWNER_SECURITY_INFORMATION, owner, nil, acl, nil)
		if err == nil {
			if windows.GetCurrentProcessToken().IsElevated() {
				repairTree(obj.final, owner)
			}
			return nil
		}
		// Taking ownership needs WRITE_OWNER, which the current list
		// may not grant; the access list alone is what matters.
	}
	return windows.SetSecurityInfo(obj.h, windows.SE_FILE_OBJECT, info, nil, nil, acl, nil)
}

// repairTree goes through everything inside root (a final path) after an
// elevated run has set root's list and owner, and makes sure the user can
// use it: whatever belongs to Administrators (made by an elevated run) is
// given to user, and whatever lists only inherited entries yet has none
// for the user (Windows passes root's new entries on when its list is set;
// this is the check that it did) inherits again.
//
// It follows no links: each entry is opened as itself
// (FILE_FLAG_OPEN_REPARSE_POINT), a junction or symbolic link is left as
// it is and not entered, and an entry whose final path is not inside root
// (a directory above it swapped for a link meanwhile) is not touched.
// Windows' own passing on of inherited entries does not enter links
// either; it could not, or a profile's legacy junctions ("Application
// Data", which points at its own parent) would never end.
func repairTree(root string, user *windows.SID) {
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return
	}
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		ents, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range ents {
			p := filepath.Join(dir, e.Name())
			if repairEntry(p, root, user, admins) && depth < 64 {
				walk(p, depth+1)
			}
		}
	}
	walk(root, 0)
}

// repairEntry repairs one entry of repairTree, and reports whether it is
// a directory to go into.
func repairEntry(path, root string, user, admins *windows.SID) (isDir bool) {
	u, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(u, windows.READ_CONTROL|windows.WRITE_DAC|windows.WRITE_OWNER,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &fi) != nil || fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	final, err := finalPath(h)
	if err != nil || !inProfile(final, root) || inProfile(root, final) {
		return false
	}
	si := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.OWNER_SECURITY_INFORMATION)
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, si)
	if err != nil {
		return false
	}
	if o, _, err := sd.Owner(); err == nil && o != nil && o.Equals(admins) {
		windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, user, nil, nil, nil)
	}
	if ctl, _, err := sd.Control(); err == nil && ctl&windows.SE_DACL_PROTECTED == 0 {
		if aces, err := readACEs(sd); err == nil && !grantsTo(aces, user) {
			if explicit, ok := explicitEntries(aces); ok {
				if acl, err := buildACL(explicit); err == nil && acl != nil {
					windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT,
						windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
				}
			}
		}
	}
	return fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
}

// buildACL builds an access list of entries; with none, an empty list (no
// access for anyone but what is inherited), never a missing one, which
// would let everyone in.
func buildACL(entries []windows.EXPLICIT_ACCESS) (*windows.ACL, error) {
	if len(entries) == 0 {
		b := []byte{2 /* ACL_REVISION */, 0, 8, 0 /* size */, 0, 0 /* no entries */, 0, 0}
		return (*windows.ACL)(unsafe.Pointer(&b[0])), nil
	}
	return windows.ACLFromEntries(entries, nil)
}

// grantsTo reports whether aces allow sid anything.
func grantsTo(aces []ace, sid *windows.SID) bool {
	for _, a := range aces {
		if a.Type == windows.ACCESS_ALLOWED_ACE_TYPE && a.SID != nil && a.SID.Equals(sid) {
			return true
		}
	}
	return false
}

// explicitEntries are the entries of aces that were not inherited, to set
// again with the inherited ones recomputed; ok is false if there is an
// entry other than a plain allow or deny, which this does not rewrite.
func explicitEntries(aces []ace) (entries []windows.EXPLICIT_ACCESS, ok bool) {
	const inheritFlags = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE | windows.NO_PROPAGATE_INHERIT_ACE | windows.INHERIT_ONLY_ACE
	for _, a := range aces {
		if a.Flags&windows.INHERITED_ACE != 0 {
			continue
		}
		mode := windows.ACCESS_MODE(windows.GRANT_ACCESS)
		switch a.Type {
		case windows.ACCESS_ALLOWED_ACE_TYPE:
		case windows.ACCESS_DENIED_ACE_TYPE:
			mode = windows.DENY_ACCESS
		default:
			return nil, false
		}
		entries = append(entries, windows.EXPLICIT_ACCESS{
			AccessPermissions: a.Mask,
			AccessMode:        mode,
			Inheritance:       uint32(a.Flags & inheritFlags),
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(a.SID),
			},
		})
	}
	return entries, true
}

// hasPrivateACL reports whether the access list of the object h is open on is protected and is
// exactly privateEntries(sids), in that order, and (when owner is not nil)
// whether owner owns it.
func hasPrivateACL(h windows.Handle, sids []*windows.SID, owner *windows.SID) bool {
	si := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.OWNER_SECURITY_INFORMATION)
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, si)
	if err != nil {
		return false
	}
	if ctl, _, err := sd.Control(); err != nil || ctl&windows.SE_DACL_PROTECTED == 0 {
		return false
	}
	if owner != nil {
		if o, _, err := sd.Owner(); err != nil || o == nil || !o.Equals(owner) {
			return false
		}
	}
	aces, err := readACEs(sd)
	if err != nil || len(aces) != len(sids) {
		return false
	}
	for i, a := range aces {
		if a.Type != windows.ACCESS_ALLOWED_ACE_TYPE || a.Flags != privateInherit || a.Mask != fileAllAccess || !a.SID.Equals(sids[i]) {
			return false
		}
	}
	return true
}

// ace is one entry of an access list, as read back.
type ace struct {
	Type  byte
	Flags byte
	Mask  windows.ACCESS_MASK
	SID   *windows.SID
}

// readACEs returns the entries of sd's access list (nil for a missing
// list, which grants everyone everything).
func readACEs(sd *windows.SECURITY_DESCRIPTOR) ([]ace, error) {
	dacl, _, err := sd.DACL()
	if err != nil {
		if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) {
			return nil, nil
		}
		return nil, err
	}
	if dacl == nil {
		return nil, nil
	}
	var out []ace
	for i := uint16(0); i < dacl.AceCount; i++ {
		var a *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(i), &a); err != nil {
			return nil, err
		}
		e := ace{Type: a.Header.AceType, Flags: a.Header.AceFlags, Mask: a.Mask}
		if e.Type == windows.ACCESS_ALLOWED_ACE_TYPE || e.Type == windows.ACCESS_DENIED_ACE_TYPE {
			e.SID = (*windows.SID)(unsafe.Pointer(&a.SidStart))
		}
		out = append(out, e)
	}
	return out, nil
}

// IsPrivate reports whether path (a file or directory) is accessible only
// to the accounts MakePrivate allows.
func IsPrivate(path string) (bool, error) {
	obj, err := openObject(path)
	if err != nil {
		return false, err
	}
	defer obj.close()
	sids, _, err := privateSIDs(obj)
	if err != nil {
		return false, err
	}
	sd, err := windows.GetSecurityInfo(obj.h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return false, err
	}
	if dacl == nil {
		return false, nil // no list at all: everyone has full access
	}
	aces, err := readACEs(sd)
	if err != nil {
		return false, err
	}
	for _, a := range aces {
		if a.Type != windows.ACCESS_ALLOWED_ACE_TYPE {
			continue // a deny entry grants nobody anything
		}
		allowed := false
		for _, ok := range sids {
			allowed = allowed || a.SID.Equals(ok)
		}
		if !allowed {
			return false, nil
		}
	}
	return true, nil
}

// AccessReport describes who may use path and who this process is, for a
// log line when this process cannot write where it should: the owner and
// access list (SDDL), this process's user, whether it is elevated, and
// whether its token can use the Administrators group (UAC's filtered
// token holds it "deny only"). SIDs identify accounts on this machine;
// they are not secrets.
func AccessReport(path string) string {
	var b strings.Builder
	si := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.OWNER_SECURITY_INFORMATION)
	if sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, si); err != nil {
		fmt.Fprintf(&b, "acl: %v", err)
	} else {
		fmt.Fprintf(&b, "acl: %s", sd.String())
	}
	if final := resolvePath(path); final != path {
		fmt.Fprintf(&b, "; final path: %s", final)
	}
	token := windows.GetCurrentProcessToken()
	if u, err := token.GetTokenUser(); err == nil {
		fmt.Fprintf(&b, "; user: %s", u.User.Sid.String())
	}
	fmt.Fprintf(&b, "; elevated: %v; administrators: %s", token.IsElevated(), adminsState(token))
	return b.String()
}

// adminsState says how token holds the Administrators group: "enabled",
// "deny-only" (UAC's filtered token), "disabled" or "absent".
func adminsState(token windows.Token) string {
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return "unknown"
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		return "unknown"
	}
	for _, g := range groups.AllGroups() {
		if !g.Sid.Equals(admins) {
			continue
		}
		switch {
		case g.Attributes&windows.SE_GROUP_USE_FOR_DENY_ONLY != 0:
			return "deny-only"
		case g.Attributes&windows.SE_GROUP_ENABLED != 0:
			return "enabled"
		default:
			return "disabled"
		}
	}
	return "absent"
}

// repairHint says what to do about an AccessError.
const repairHint = "start RemoHop once as administrator (right-click it, Run as administrator) to repair it, then start it as usual"
