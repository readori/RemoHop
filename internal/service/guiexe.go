package service

import "debug/pe"

// guiExe reports whether the file at path is a Windows program linked for
// the GUI subsystem (the desktop app, built -H windowsgui), as opposed to a
// console program (the remohop command) or something that is not a Windows
// program at all.
func guiExe(path string) bool {
	f, err := pe.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	switch h := f.OptionalHeader.(type) {
	case *pe.OptionalHeader64:
		return h.Subsystem == pe.IMAGE_SUBSYSTEM_WINDOWS_GUI
	case *pe.OptionalHeader32:
		return h.Subsystem == pe.IMAGE_SUBSYSTEM_WINDOWS_GUI
	}
	return false
}
