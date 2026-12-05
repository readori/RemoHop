//go:build windows

package service

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

const trustedInstaller = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"

func TestAdminOnlySecurityDescriptors(t *testing.T) {
	for _, c := range []struct {
		name, sddl string
		want       bool
	}{
		{"Program Files", "O:" + trustedInstaller + "D:PAI(A;;FA;;;" + trustedInstaller + ")(A;OICIIO;GA;;;CO)(A;;0x1200a9;;;BU)(A;;FA;;;SY)(A;;FA;;;BA)", true},
		{"Windows Temp: users may add files", "O:SYD:P(A;CI;0x100026;;;BU)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", false},
		{"owned by Users", "O:BUD:P(A;;FA;;;SY)(A;;FA;;;BA)", false},
		{"no list", "O:BAD:NO_ACCESS_CONTROL", false},
		{"users write only what is created inside", "O:BAD:P(A;OICIIO;FA;;;BU)(A;;FA;;;SY)(A;;FA;;;BA)", true},
		{"a deny entry", "O:BAD:P(D;;FA;;;BU)(A;;FA;;;SY)(A;;FA;;;BA)", true},
		{"authenticated users modify", "O:BAD:P(A;OICI;0x1301bf;;;AU)(A;;FA;;;SY)", false},
		{"the user may delete it", "O:BAD:P(A;;0x10000;;;S-1-5-21-1-2-3-1001)(A;;FA;;;SY)", false},
	} {
		sd, err := windows.SecurityDescriptorFromString(c.sddl)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := sdOnlyTrusted(sd, writeRights); got != c.want {
			t.Errorf("%s: sdOnlyTrusted = %v, want %v", c.name, got, c.want)
		}
	}
	// Above the file's directory, adding a folder is not a threat.
	sd, _ := windows.SecurityDescriptorFromString("O:SYD:P(A;;0x100024;;;AU)(A;;FA;;;SY)")
	if !sdOnlyTrusted(sd, replaceRights|fileDeleteChild) {
		t.Error("a directory above in which users may only add folders is not admin-only")
	}
}

// On a real file system: a system binary runs where it is; one in the
// Windows directory's Temp folder, or in a Program Files folder users may
// write to, is copied.
func TestAdminOnlyLocationOnDisk(t *testing.T) {
	root := os.Getenv("SystemRoot")
	if root == "" {
		t.Skip("no SystemRoot")
	}
	if cmd := filepath.Join(root, "System32", "cmd.exe"); !adminOnlyLocation(cmd) {
		t.Errorf("%s is not admin-only", cmd)
	}
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("the rest needs an elevated process")
	}
	temp, err := os.MkdirTemp(filepath.Join(root, "Temp"), "remohop-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(temp)
	exe := filepath.Join(temp, "remohop.exe")
	if err := os.WriteFile(exe, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !underAdminRoot(exe) {
		t.Fatalf("%s is not under the Windows directory", exe)
	}
	if adminOnlyLocation(exe) {
		t.Errorf("%s (users may write to Temp) is taken for admin-only", exe)
	}

	pf := os.Getenv("ProgramFiles")
	if pf == "" {
		t.Skip("no ProgramFiles")
	}
	dir, err := os.MkdirTemp(pf, "remohop-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	exe = filepath.Join(dir, "remohop.exe")
	if err := os.WriteFile(exe, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Owned by Administrators with Program Files' own list, as an
	// installer running as SYSTEM leaves it. (What this test creates
	// would otherwise inherit full control for the account running it,
	// from Program Files' CREATOR OWNER entry, and that account's
	// processes without elevation could write to it.)
	setSD := func(p, sddl string) {
		t.Helper()
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatal(err)
		}
		owner, _, _ := sd.Owner()
		dacl, _, _ := sd.DACL()
		if err := windows.SetNamedSecurityInfo(p, windows.SE_FILE_OBJECT,
			windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
			owner, nil, dacl, nil); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
	}
	const installed = "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)"
	setSD(exe, installed)
	setSD(dir, installed)
	if !adminOnlyLocation(exe) {
		t.Errorf("%s (Program Files' list) is not admin-only", exe)
	}
	// Users may now add files to the folder.
	setSD(dir, "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;;0x100026;;;BU)")
	if adminOnlyLocation(exe) {
		t.Errorf("%s (users may add files next to it) is taken for admin-only", exe)
	}
}
