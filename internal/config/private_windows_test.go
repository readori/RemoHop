//go:build windows

package config

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func wellKnown(t *testing.T, k windows.WELL_KNOWN_SID_TYPE) *windows.SID {
	t.Helper()
	s, err := windows.CreateWellKnownSid(k)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func currentUser(t *testing.T) *windows.SID {
	t.Helper()
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	return u.User.Sid
}

// ownTempDir is a temporary directory of the user's own (the profile's
// temporary folder, normally).
func ownTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if !isOwn(dir) {
		t.Skipf("the temporary directory %s is outside the user's profile", dir)
	}
	return dir
}

func aclOf(t *testing.T, path string) (*windows.SECURITY_DESCRIPTOR, []ace) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	aces, err := readACEs(sd)
	if err != nil {
		t.Fatal(err)
	}
	return sd, aces
}

// setACL gives path a protected list granting access to sids only (and
// puts the private list back at the end of the test, so that it can be
// removed). The test's user stays the owner, who may always change the
// list.
func setACL(t *testing.T, path string, mask windows.ACCESS_MASK, sids ...*windows.SID) {
	t.Helper()
	var entries []windows.EXPLICIT_ACCESS
	for _, e := range privateEntries(sids) {
		e.AccessPermissions = mask
		entries = append(entries, e)
	}
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { MakePrivate(path) })
}

// The list MakePrivate builds: full access (FILE_ALL_ACCESS, not a
// generic right) for each account, inherited by files and directories.
func TestPrivateEntries(t *testing.T) {
	if fileAllAccess != 0x1f01ff {
		t.Fatalf("fileAllAccess = %#x, want FILE_ALL_ACCESS (0x1f01ff)", fileAllAccess)
	}
	sids := []*windows.SID{currentUser(t), wellKnown(t, windows.WinLocalSystemSid), wellKnown(t, windows.WinBuiltinAdministratorsSid)}
	acl, err := windows.ACLFromEntries(privateEntries(sids), nil)
	if err != nil {
		t.Fatal(err)
	}
	if acl.AceCount != 3 {
		t.Fatalf("%d entries, want 3", acl.AceCount)
	}
	for i := range sids {
		var a *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, uint32(i), &a); err != nil {
			t.Fatal(err)
		}
		sid := (*windows.SID)(unsafe.Pointer(&a.SidStart))
		if a.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || a.Header.AceFlags != windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE ||
			a.Mask != 0x1f01ff || !sid.Equals(sids[i]) {
			t.Errorf("entry %d: type %d flags %#x mask %#x sid %s; want allow, OI|CI, 0x1f01ff, %s",
				i, a.Header.AceType, a.Header.AceFlags, a.Mask, sid, sids[i])
		}
	}
}

// A directory of the user's own (the test's temporary directory is in
// the profile) gets the user, SYSTEM and Administrators, nobody else; the
// user owns it; files made in it inherit the user's full access.
func TestMakePrivateOwnDir(t *testing.T) {
	dir := ownTempDir(t)
	if err := MakePrivate(dir); err != nil {
		t.Fatal(err)
	}
	user := currentUser(t)
	sd, aces := aclOf(t, dir)
	if ctl, _, _ := sd.Control(); ctl&windows.SE_DACL_PROTECTED == 0 {
		t.Error("the list is not protected from inheritance")
	}
	if o, _, err := sd.Owner(); err != nil || !o.Equals(user) {
		t.Errorf("owner %v (%v), want the user %s", o, err, user)
	}
	want := []*windows.SID{user, wellKnown(t, windows.WinLocalSystemSid), wellKnown(t, windows.WinBuiltinAdministratorsSid)}
	if len(aces) != len(want) {
		t.Fatalf("%d entries (%s), want %d", len(aces), sd, len(want))
	}
	for i, a := range aces {
		if a.Type != windows.ACCESS_ALLOWED_ACE_TYPE || a.Mask != fileAllAccess || !a.SID.Equals(want[i]) {
			t.Errorf("entry %d: %+v, want full access for %s", i, a, want[i])
		}
	}
	if ok, err := IsPrivate(dir); err != nil || !ok {
		t.Errorf("IsPrivate = %v, %v", ok, err)
	}
	if err := CanWrite(dir); err != nil {
		t.Errorf("CanWrite: %v", err)
	}
	sub := filepath.Join(dir, "webview")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	_, aces = aclOf(t, sub)
	found := false
	for _, a := range aces {
		if a.Type == windows.ACCESS_ALLOWED_ACE_TYPE && a.SID.Equals(user) && a.Mask == fileAllAccess && a.Flags&windows.INHERITED_ACE != 0 {
			found = true
		}
		for _, k := range []windows.WELL_KNOWN_SID_TYPE{windows.WinWorldSid, windows.WinBuiltinUsersSid, windows.WinAuthenticatedUserSid} {
			if a.SID != nil && a.SID.Equals(wellKnown(t, k)) {
				t.Errorf("a subdirectory lets %s in", a.SID)
			}
		}
	}
	if !found {
		t.Error("a subdirectory did not inherit the user's full access")
	}
	// Set again, a list already right is left alone.
	if !hasPrivateACLAt(t, dir, want, user) {
		t.Error("hasPrivateACL is false for the list MakePrivate set")
	}
	if err := MakePrivate(dir); err != nil {
		t.Fatal(err)
	}
}

// A directory an elevated run locked to SYSTEM and Administrators (what
// the old MakePrivate did when it judged a directory not the user's own)
// is useless to the same administrator without elevation, whose token
// holds Administrators "deny only". MakePrivate puts the user back, and
// keeps everyone else out.
func TestMakePrivateRepairsLockedDir(t *testing.T) {
	dir := ownTempDir(t)
	system, admins := wellKnown(t, windows.WinLocalSystemSid), wellKnown(t, windows.WinBuiltinAdministratorsSid)
	setACL(t, dir, fileAllAccess, system, admins)
	if hasPrivateACLAt(t, dir, []*windows.SID{currentUser(t), system, admins}, nil) {
		t.Fatal("a list without the user passes for the private one")
	}
	if err := MakePrivate(dir); err != nil {
		t.Fatal(err)
	}
	_, aces := aclOf(t, dir)
	if len(aces) != 3 || !aces[0].SID.Equals(currentUser(t)) || aces[0].Mask != fileAllAccess {
		t.Errorf("after the repair: %+v, want the user's full access first, then SYSTEM and Administrators", aces)
	}
	if err := CanWrite(dir); err != nil {
		t.Errorf("CanWrite after the repair: %v", err)
	}
}

// The list earlier versions set (GENERIC_ALL for the same accounts) is
// private, and is replaced with the current one on the next start.
func TestMakePrivateUpgradesGenericList(t *testing.T) {
	dir := ownTempDir(t)
	user, system, admins := currentUser(t), wellKnown(t, windows.WinLocalSystemSid), wellKnown(t, windows.WinBuiltinAdministratorsSid)
	setACL(t, dir, windows.GENERIC_ALL, user, system, admins)
	if ok, err := IsPrivate(dir); err != nil || !ok {
		t.Errorf("IsPrivate of the old list = %v, %v", ok, err)
	}
	if err := MakePrivate(dir); err != nil {
		t.Fatal(err)
	}
	if !hasPrivateACLAt(t, dir, []*windows.SID{user, system, admins}, user) {
		_, aces := aclOf(t, dir)
		t.Errorf("not upgraded: %+v", aces)
	}
}

// A user's own private directory is private, but not the administrators'
// only: the user can change what is in it.
func TestIsAdminOnly(t *testing.T) {
	dir := ownTempDir(t)
	if err := MakePrivate(dir); err != nil {
		t.Fatal(err)
	}
	if ok, err := IsPrivate(dir); err != nil || !ok {
		t.Fatalf("IsPrivate = %v, %v", ok, err)
	}
	if ok, err := IsAdminOnly(dir); err != nil || ok {
		t.Errorf("IsAdminOnly = %v, %v for a user's own directory", ok, err)
	}
	acl, err := windows.SecurityDescriptorFromString("D:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	if err != nil {
		t.Fatal(err)
	}
	d, _, err := acl.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, d, nil); err != nil {
		t.Fatal(err)
	}
	if ok, err := IsAdminOnly(dir); err != nil || !ok {
		t.Errorf("IsAdminOnly = %v, %v for a directory of SYSTEM and the Administrators", ok, err)
	}
}

// A directory that lets Users in is not private.
func TestIsPrivateRefusesUsers(t *testing.T) {
	dir := t.TempDir()
	setACL(t, dir, fileAllAccess, currentUser(t), wellKnown(t, windows.WinBuiltinUsersSid))
	if ok, err := IsPrivate(dir); err != nil || ok {
		t.Errorf("IsPrivate = %v, %v; want false", ok, err)
	}
}

// Run elevated (as on the CI's Windows runners), a machine-wide
// directory outside the user's own leaves the administrator's account
// out: only SYSTEM and Administrators.
func TestMakePrivateMachineDirElevated(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs an elevated process")
	}
	base := os.Getenv("ProgramData")
	if base == "" || isOwn(base) {
		t.Skip("no %ProgramData% outside the profile")
	}
	dir, err := os.MkdirTemp(base, "remohop-private-test-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := MakePrivate(dir); err != nil {
		t.Fatal(err)
	}
	_, aces := aclOf(t, dir)
	for _, a := range aces {
		if a.SID != nil && a.SID.Equals(currentUser(t)) {
			t.Errorf("the elevated user's account is in a machine-wide directory: %+v", aces)
		}
	}
	if len(aces) != 2 {
		t.Errorf("%d entries, want SYSTEM and Administrators", len(aces))
	}
}

// An elevated run (another administrator, or SYSTEM) pointed at a
// directory in another account's profile keeps that account in the list:
// on hardware, a run as SYSTEM with REMOHOP_CONFIG_DIR set to a user's
// settings left only SYSTEM and Administrators, and the user's app could
// no longer read its settings.
func TestMakePrivateOtherProfileElevated(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs an elevated process")
	}
	base := os.Getenv("SystemDrive") + `\`
	other, err := os.MkdirTemp(base, "remohop-profile-test-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.RemoveAll(other) })
	if isOwn(other) {
		t.Skipf("%s counts as the user's own", other)
	}
	dir := filepath.Join(other, "AppData", "Roaming", "remohop")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const otherSID = "S-1-5-21-1111111111-2222222222-3333333333-1001"
	saved := profileList
	profileList = func() map[string]string {
		return map[string]string{otherSID: other, "S-1-5-18": base}
	}
	t.Cleanup(func() { profileList = saved })

	if err := MakePrivate(dir); err != nil {
		t.Fatal(err)
	}
	want, _ := windows.StringToSid(otherSID)
	if !hasPrivateACLAt(t, dir, []*windows.SID{want, wellKnown(t, windows.WinLocalSystemSid), wellKnown(t, windows.WinBuiltinAdministratorsSid)}, nil) {
		sd, _ := aclOf(t, dir)
		t.Errorf("the profile's account is not kept first: %s", sd)
	}
	// The elevated account itself is not added, and a directory in no
	// profile still gets SYSTEM and Administrators only.
	_, aces := aclOf(t, dir)
	for _, a := range aces {
		if a.SID != nil && a.SID.Equals(currentUser(t)) {
			t.Errorf("the elevated account is in another account's directory: %+v", aces)
		}
	}
	lone := filepath.Join(base, filepath.Base(other)+"-none")
	if err := os.Mkdir(lone, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(lone) })
	if err := MakePrivate(lone); err != nil {
		t.Fatal(err)
	}
	if _, aces := aclOf(t, lone); len(aces) != 2 {
		t.Errorf("a directory in no profile: %+v, want SYSTEM and Administrators", aces)
	}
}

func TestProfileOwner(t *testing.T) {
	saved := profileList
	t.Cleanup(func() { profileList = saved })
	profileList = func() map[string]string {
		return map[string]string{
			"S-1-5-21-1-2-3-1001": `C:\Users\other`,
			"S-1-5-21-1-2-3-1002": `C:\Users\me`,
			"S-1-5-18":            `C:\Windows\System32\config\systemprofile`,
		}
	}
	me, _ := windows.StringToSid("S-1-5-21-1-2-3-1002")
	if s := profileOwner(`C:\Users\other\AppData\Roaming\remohop`, me); s == nil || s.String() != "S-1-5-21-1-2-3-1001" {
		t.Errorf("another account's profile: %v", s)
	}
	for _, dir := range []string{`C:\Users\me\AppData\Roaming\remohop`, `C:\ProgramData\RemoHop`, `C:\Windows\System32\config\systemprofile\AppData\remohop`, `C:\Users\otherwise`} {
		if s := profileOwner(dir, me); s != nil {
			t.Errorf("%s: %v, want none", dir, s)
		}
	}
}

// isOwn reports whether privateSIDs counts dir as the user's own.
func isOwn(dir string) bool {
	obj, err := openObject(dir)
	if err != nil {
		return false
	}
	defer obj.close()
	_, own, err := privateSIDs(obj)
	return err == nil && own
}

func privateSIDsOf(t *testing.T, dir string) ([]*windows.SID, bool, error) {
	t.Helper()
	obj, err := openObject(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer obj.close()
	return privateSIDs(obj)
}

func hasPrivateACLAt(t *testing.T, dir string, sids []*windows.SID, owner *windows.SID) bool {
	t.Helper()
	obj, err := openObject(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer obj.close()
	return hasPrivateACL(obj.h, sids, owner)
}

func TestOwnDir(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(root, "Users", "Administrator")
	programData := filepath.Join(root, "ProgramData")
	machine := []string{programData}
	redirected := filepath.Join(root, "D", "Redirected", "Administrator", "AppData", "Roaming")
	for _, c := range []struct {
		name     string
		dir      string
		elevated bool
		env      []string
		want     bool
	}{
		{"profile", filepath.Join(profile, "AppData", "Roaming", "remohop"), false, nil, true},
		{"profile, elevated", filepath.Join(profile, "AppData", "Roaming", "remohop"), true, nil, true},
		{"redirected AppData", filepath.Join(redirected, "remohop", "webview"), false, []string{redirected}, true},
		// The environment can be set by any program of the user's; an
		// elevated run does not trust it.
		{"redirected AppData, elevated", filepath.Join(redirected, "remohop"), true, []string{redirected}, false},
		{"APPDATA pointed at a machine directory, elevated", filepath.Join(root, "Machine", "RemoHop"), true, []string{filepath.Join(root, "Machine")}, false},
		// ProgramData is never anyone's own, whatever names it.
		{"APPDATA pointed at ProgramData, elevated", filepath.Join(programData, "RemoHop"), true, []string{programData}, false},
		{"APPDATA pointed at ProgramData", filepath.Join(programData, "RemoHop"), false, []string{programData}, false},
		{"ProgramData", filepath.Join(programData, "RemoHop"), true, nil, false},
		{"another profile", filepath.Join(root, "Users", "Administrator2"), false, []string{profile}, false},
	} {
		if got := ownDir(c.dir, c.elevated, profile, c.env, machine); got != c.want {
			t.Errorf("%s: ownDir(%q) = %v, want %v", c.name, c.dir, got, c.want)
		}
	}
	// A profile inside ProgramData (it should not happen) does not make
	// ProgramData the user's.
	if ownDir(filepath.Join(programData, "x"), true, programData, nil, machine) {
		t.Error("a directory in ProgramData is own")
	}
	// The real ProgramData is in the list.
	if pd := os.Getenv("ProgramData"); pd != "" && !isMachine(pd) {
		t.Errorf("machineDirs() = %q lacks %%ProgramData%%", machineDirs())
	}
}

func isMachine(dir string) bool {
	for _, m := range machineDirs() {
		if inProfile(dir, m) {
			return true
		}
	}
	return false
}

// An elevated process whose %APPDATA% names ProgramData (set by a
// program running without elevation, through HKCU\Environment) leaves
// the user out of a directory there, and does not take it over.
func TestMakePrivateElevatedSpoofedAppData(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs an elevated process")
	}
	base := os.Getenv("ProgramData")
	if base == "" {
		t.Skip("no %ProgramData%")
	}
	dir, err := os.MkdirTemp(base, "remohop-spoof-test-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("APPDATA", base)
	t.Setenv("LOCALAPPDATA", base)
	t.Setenv("USERPROFILE", base)
	sids, own, err := privateSIDsOf(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if own || len(sids) != 2 {
		t.Fatalf("privateSIDs = %d accounts, own %v; want SYSTEM and Administrators only", len(sids), own)
	}
	before, _ := aclOf(t, dir)
	ownerBefore, _, _ := before.Owner()
	if err := MakePrivate(dir); err != nil {
		t.Fatal(err)
	}
	sd, aces := aclOf(t, dir)
	user := currentUser(t)
	for _, a := range aces {
		if a.SID != nil && a.SID.Equals(user) {
			t.Errorf("the user is in %s: %s", dir, sd)
		}
	}
	if o, _, err := sd.Owner(); err == nil && ownerBefore != nil && !o.Equals(ownerBefore) {
		t.Errorf("the owner of %s changed from %s to %s", dir, ownerBefore, o)
	}
}

func TestAccessReport(t *testing.T) {
	dir := t.TempDir()
	r := AccessReport(dir)
	for _, s := range []string{"acl: ", "user: " + currentUser(t).String(), "elevated: ", "administrators: "} {
		if !strings.Contains(r, s) {
			t.Errorf("AccessReport = %q, missing %q", r, s)
		}
	}
}

// machineTarget is a new directory under %ProgramData%, private to
// SYSTEM and Administrators as the service's state is, for an elevated
// test; with its owner.
func machineTarget(t *testing.T) (string, *windows.SID) {
	t.Helper()
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs an elevated process")
	}
	base := os.Getenv("ProgramData")
	if base == "" {
		t.Skip("no %ProgramData%")
	}
	dir, err := os.MkdirTemp(base, "remohop-junction-test-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := MakePrivate(dir); err != nil {
		t.Fatal(err)
	}
	sd, aces := aclOf(t, dir)
	if len(aces) != 2 {
		t.Fatalf("the machine directory is not SYSTEM and Administrators only: %s", sd)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		t.Fatal(err)
	}
	return dir, owner
}

// junction makes link a directory junction to target (mklink /J needs no
// privilege: any program of the user's can make one in the profile), and
// removes it at the end of the test, before what it points at.
func junction(t *testing.T, link, target string) {
	t.Helper()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	t.Cleanup(func() {
		if err := os.Remove(link); err != nil { // the junction, not its target
			t.Errorf("removing the junction %s: %v", link, err)
		}
	})
}

// checkUntouched fails if dir lets the user in or changed owner.
func checkUntouched(t *testing.T, dir string, owner *windows.SID) {
	t.Helper()
	sd, aces := aclOf(t, dir)
	user := currentUser(t)
	for _, a := range aces {
		if a.SID != nil && a.SID.Equals(user) {
			t.Errorf("the user is in %s: %s", dir, sd)
		}
	}
	if o, _, err := sd.Owner(); err != nil || !o.Equals(owner) {
		t.Errorf("the owner of %s is %v (%v), was %s", dir, o, err, owner)
	}
}

// A junction in the user's profile that points at a machine-wide
// directory (made by a program running without elevation, waiting for an
// elevated step to make "its" directory private) does not hand that
// directory to the user.
func TestMakePrivateJunctionToMachineDir(t *testing.T) {
	target, owner := machineTarget(t)
	link := filepath.Join(ownTempDir(t), "remohop")
	junction(t, link, target)
	if isOwn(link) {
		t.Error("a junction to %ProgramData% counts as own")
	}
	if err := MakePrivate(link); err != nil {
		t.Fatal(err)
	}
	checkUntouched(t, target, owner)
}

// The same with the junction a level up: profile\junction\RemoHop.
func TestMakePrivateParentJunctionToMachineDir(t *testing.T) {
	target, owner := machineTarget(t)
	sub := filepath.Join(target, "RemoHop")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := MakePrivate(sub); err != nil {
		t.Fatal(err)
	}
	subOwner := owner
	if sd, _ := aclOf(t, sub); sd != nil {
		subOwner, _, _ = sd.Owner()
	}
	link := filepath.Join(ownTempDir(t), "AppData")
	junction(t, link, target)
	dir := filepath.Join(link, "RemoHop")
	if isOwn(dir) {
		t.Error("a directory behind a junction to %ProgramData% counts as own")
	}
	if err := MakePrivate(dir); err != nil {
		t.Fatal(err)
	}
	checkUntouched(t, sub, subOwner)
	checkUntouched(t, target, owner)
}

// A junction inside the profile that points elsewhere in the profile is
// still not trusted by an elevated run: the user could repoint it.
func TestReparseBelow(t *testing.T) {
	root := ownTempDir(t)
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	junction(t, link, real)
	if reparseBelow(real, root) {
		t.Error("a plain directory is a reparse point")
	}
	if !reparseBelow(link, root) || !reparseBelow(filepath.Join(link, "x"), root) {
		t.Error("a junction, or a path through one, is not seen")
	}
	if got, want := resolvePath(link), resolvePath(real); !strings.EqualFold(got, want) {
		t.Errorf("resolvePath(%s) = %s, want %s", link, got, want)
	}
}

// A short (8.3) name in the existing part of a path is expanded; a part
// that does not exist yet is kept.
func TestLongPath(t *testing.T) {
	dir := t.TempDir() // %TEMP% has a short name on some machines (the CI runner's)
	want := filepath.Join(longPath(dir), "missing", "x")
	if got := longPath(filepath.Join(dir, "missing", "x")); !strings.EqualFold(got, want) {
		t.Errorf("longPath = %s, want %s", got, want)
	}
	if got := longPath(""); got != "" {
		t.Errorf("longPath(\"\") = %q", got)
	}
}

// A settings folder this process may not use is ErrNoAccess for Lock,
// not "locked by another remohop process" (case 2b on hardware: the app
// said it was already running).
func TestLockNoAccessWindows(t *testing.T) {
	dir := ownTempDir(t)
	setACL(t, dir, fileAllAccess, wellKnown(t, windows.WinLocalSystemSid))
	if _, err := Lock(filepath.Join(dir, "desktop")); !errors.Is(err, ErrNoAccess) || errors.Is(err, ErrLocked) {
		t.Errorf("Lock = %v; want ErrNoAccess", err)
	}
	if err := CheckAccess(dir); !errors.Is(err, ErrNoAccess) {
		t.Errorf("CheckAccess = %v; want ErrNoAccess", err)
	}
}

// setOwner gives path to owner (an elevated process may give it to
// Administrators).
func setOwner(t *testing.T, path string, owner *windows.SID) {
	t.Helper()
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, owner, nil, nil, nil); err != nil {
		t.Fatalf("setting the owner of %s: %v", path, err)
	}
}

// protect gives path a protected list with only sids' full access (none:
// an empty list, which lets nobody in), as icacls /inheritance:r /T
// leaves it.
func protect(t *testing.T, path string, sids ...*windows.SID) {
	t.Helper()
	var entries []windows.EXPLICIT_ACCESS
	for _, e := range privateEntries(sids) {
		e.Inheritance = 0
		entries = append(entries, e)
	}
	acl, err := buildACL(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatalf("protecting %s: %v", path, err)
	}
}

// Case 2b: the settings folder listing only SYSTEM and Administrators,
// the folder itself the user's, and inside what icacls /inheritance:r /T
// left on hardware: files with an empty list belonging to
// Administrators, a file with a list nobody may read, and a directory
// tree protected with SYSTEM and Administrators only. One elevated run
// (RepairAccess) repairs all of it: the user is back on the folder (and
// owns it), and everything inside belongs to the user and inherits the
// user's full access. A junction inside leads to a machine directory that
// is left as it was.
func TestRepairAccessElevated(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs an elevated process")
	}
	target, targetOwner := machineTarget(t)
	targetFile := filepath.Join(target, "service.state")
	if err := os.WriteFile(targetFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	targetFileOwner := wellKnown(t, windows.WinBuiltinAdministratorsSid)
	setOwner(t, targetFile, targetFileOwner)

	root := ownTempDir(t)
	user, system, admins := currentUser(t), wellKnown(t, windows.WinLocalSystemSid), wellKnown(t, windows.WinBuiltinAdministratorsSid)
	webview := filepath.Join(root, "webview")
	lock, log, url := filepath.Join(root, "desktop.lock"), filepath.Join(root, "desktop.log"), filepath.Join(root, "desktop.url")
	ebw := filepath.Join(webview, "EBWebView")
	state := filepath.Join(ebw, "Local State")
	files := []string{lock, log, url, webview, ebw, state}
	for _, f := range files {
		var err error
		if f == webview || f == ebw {
			err = os.Mkdir(f, 0o700)
		} else {
			err = os.WriteFile(f, nil, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	// The lockout, deepest first so that each step can still get in.
	protect(t, state, system, admins)
	setOwner(t, state, admins)
	protect(t, ebw, system, admins)
	setOwner(t, ebw, admins)
	protect(t, webview, system, admins)
	setOwner(t, webview, admins)
	for _, f := range []string{lock, log} {
		setOwner(t, f, admins)
		protect(t, f)
	}
	protect(t, url) // owned by the user, readable by nobody
	setACL(t, root, fileAllAccess, system, admins)
	setOwner(t, root, user)
	// Made after the lockout, so that only the repair could reach
	// through it.
	junction(t, filepath.Join(webview, "link"), target)

	r := RepairAccess(root)
	if !r.Ran || r.Failed != 0 || r.Err != nil {
		t.Fatalf("RepairAccess = %+v", r)
	}
	if r.Fixed < len(files) {
		t.Errorf("RepairAccess fixed %d, want at least %d", r.Fixed, len(files))
	}
	if !hasPrivateACLAt(t, root, []*windows.SID{user, system, admins}, user) {
		sd, _ := aclOf(t, root)
		t.Errorf("the folder is not repaired: %s", sd)
	}
	for _, f := range files {
		sd, aces := aclOf(t, f)
		if o, _, err := sd.Owner(); err != nil || !o.Equals(user) {
			t.Errorf("%s belongs to %v, want the user", f, o)
		}
		ok := false
		for _, a := range aces {
			ok = ok || (a.Type == windows.ACCESS_ALLOWED_ACE_TYPE && a.SID.Equals(user) && a.Mask == fileAllAccess && a.Flags&windows.INHERITED_ACE != 0)
		}
		if !ok {
			t.Errorf("%s does not inherit the user's full access: %s", f, sd)
		}
		if ctl, _, _ := sd.Control(); ctl&windows.SE_DACL_PROTECTED != 0 {
			t.Errorf("%s is still protected from inheriting: %s", f, sd)
		}
	}
	checkUntouched(t, target, targetOwner)
	checkUntouched(t, targetFile, targetFileOwner)

	// A second run finds nothing to do.
	if r := RepairAccess(root); !r.Ran || r.Fixed != 0 || r.Failed != 0 {
		t.Errorf("a second RepairAccess = %+v, want nothing to do", r)
	}
}

// A run without elevation repairs nothing.
func TestRepairAccessNotElevated(t *testing.T) {
	if windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs a process without elevation")
	}
	if r := RepairAccess(t.TempDir()); r.Ran || r.Fixed != 0 {
		t.Errorf("RepairAccess = %+v, want nothing done", r)
	}
}

// The private list in another order (an icacls /grant appends the user
// after SYSTEM and Administrators) counts as the private list, so that
// MakePrivate does not set it again, walking everything inside, on every
// start. A missing, extra, repeated or narrower entry does not count.
func TestSamePrivateEntries(t *testing.T) {
	user, system, admins := currentUser(t), wellKnown(t, windows.WinLocalSystemSid), wellKnown(t, windows.WinBuiltinAdministratorsSid)
	full := func(sids ...*windows.SID) []ace {
		var out []ace
		for _, s := range sids {
			out = append(out, ace{Type: windows.ACCESS_ALLOWED_ACE_TYPE, Flags: privateInherit, Mask: fileAllAccess, SID: s})
		}
		return out
	}
	want := []*windows.SID{user, system, admins}
	if !samePrivateEntries(full(system, admins, user), want) {
		t.Error("the same entries in another order do not count")
	}
	narrow := full(user, system, admins)
	narrow[0].Mask = windows.GENERIC_READ
	for name, aces := range map[string][]ace{
		"missing":  full(system, admins),
		"extra":    full(user, system, admins, user),
		"repeated": full(user, user, admins),
		"narrower": narrow,
		"other":    full(wellKnown(t, windows.WinBuiltinUsersSid), system, admins),
	} {
		if samePrivateEntries(aces, want) {
			t.Errorf("%s: counts as the private list", name)
		}
	}
}

// On disk: a protected list of the user, SYSTEM and Administrators in
// another order is left as it is.
func TestMakePrivateKeepsReorderedList(t *testing.T) {
	dir := ownTempDir(t)
	sids, _, err := privateSIDsOf(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := MakePrivate(dir); err != nil {
		t.Fatal(err)
	}
	reordered := append([]*windows.SID{}, sids[1:]...)
	reordered = append(reordered, sids[0])
	acl, err := windows.ACLFromEntries(privateEntries(reordered), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
	_, before := aclOf(t, dir)
	if err := MakePrivate(dir); err != nil {
		t.Fatal(err)
	}
	_, after := aclOf(t, dir)
	if len(before) != len(after) || !before[0].SID.Equals(after[0].SID) {
		t.Errorf("the list was set again: before %+v, after %+v", before, after)
	}
	if !samePrivateEntries(after, sids) {
		t.Errorf("not the private list: %+v", after)
	}
}
