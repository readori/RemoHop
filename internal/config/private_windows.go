//go:build windows

package config

import (
	"errors"
	"fmt"
	"os"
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
func privateSIDs(dir string) (sids []*windows.SID, own bool, err error) {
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
	own = ownDir(dir, elevated, profile, envUserDirs(), machineDirs())
	if elevated && !own {
		return []*windows.SID{system, admins}, false, nil
	}
	return []*windows.SID{user.User.Sid, system, admins}, own, nil
}

// ownDir reports whether dir belongs to the user running this process:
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
// A later run without elevation repairs that if the user owns the
// directory (a run without elevation made it first): the owner may always
// rewrite the list. If an elevated run made it first, it belongs to
// Administrators and a run without elevation is locked out until an
// administrator gives it back (icacls /grant, or deleting the directory).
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
// (one created by an elevated run belongs to Administrators). The owner
// may always change the list, so a later run without elevation can repair
// it, whatever an earlier run left.
//
// A directory whose list is already the one MakePrivate sets is left
// alone: setting it again would walk everything inside (Windows passes
// inherited entries on to existing files), the web view's cache included.
func MakePrivate(dir string) error {
	sids, own, err := privateSIDs(dir)
	if err != nil {
		return err
	}
	var owner *windows.SID
	if own {
		owner = sids[0]
	}
	if hasPrivateACL(dir, sids, owner) {
		return nil
	}
	acl, err := windows.ACLFromEntries(privateEntries(sids), nil)
	if err != nil {
		return err
	}
	info := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if owner != nil {
		err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, info|windows.OWNER_SECURITY_INFORMATION, owner, nil, acl, nil)
		if err == nil {
			return nil
		}
		// Taking ownership needs WRITE_OWNER, which the current list
		// may not grant; the access list alone is what matters.
	}
	return windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, info, nil, nil, acl, nil)
}

// hasPrivateACL reports whether path's access list is protected and is
// exactly privateEntries(sids), in that order, and (when owner is not nil)
// whether owner owns it.
func hasPrivateACL(path string, sids []*windows.SID, owner *windows.SID) bool {
	si := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.OWNER_SECURITY_INFORMATION)
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, si)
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
	sids, _, err := privateSIDs(path)
	if err != nil {
		return false, err
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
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
