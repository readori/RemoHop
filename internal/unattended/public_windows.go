package unattended

import (
	"encoding/json"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// publicSDDL is PublicFile's access list: SYSTEM and the Administrators may
// do anything, the Users read it, nobody else; not inherited from the state
// directory (which admits SYSTEM and the Administrators only). A user opens
// the file by its full path without access to the directory itself, as
// Windows lets everyone pass through directories ("Bypass traverse
// checking", granted to Everyone by default).
const publicSDDL = "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FR;;;BU)"

// WritePublic replaces PublicFile in dir with p, readable by the Users. The
// file is written beside it first, given its access list and then renamed
// into place, so that a reader sees the old file or the new one, whole.
func WritePublic(dir string, p Public) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, PublicFile+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(append(b, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = setPublicACL(tmp)
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, PublicFile))
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func setPublicACL(path string) error {
	sd, err := windows.SecurityDescriptorFromString(publicSDDL)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}
