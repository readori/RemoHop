//go:build !unix && !windows

package config

import "os"

// MakePrivate is a no-op where there are neither Unix permission bits nor
// Windows access lists to set.
func MakePrivate(dir string) error { return nil }

// IsPrivate reports whether path is inaccessible to group and others.
func IsPrivate(path string) (bool, error) {
	st, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	return st.Mode().Perm()&0o077 == 0, nil
}

// AccessReport describes who may use path, for a log line when this
// process cannot write where it should.
func AccessReport(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return err.Error()
	}
	return "mode: " + st.Mode().Perm().String()
}

// repairHint says what to do about an AccessError on dir.
func repairHint(dir string) string {
	return "make the folder and everything in it writable by this account again"
}

// RepairAccess does nothing here.
func RepairAccess(dir string) RepairResult { return RepairResult{} }
