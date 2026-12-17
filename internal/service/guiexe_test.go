package service

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// writePE writes a minimal 64-bit Windows program header (no sections)
// linked for the given subsystem.
func writePE(t *testing.T, path string, subsystem uint16) {
	t.Helper()
	var b bytes.Buffer
	dos := make([]byte, 0x40)
	copy(dos, "MZ")
	binary.LittleEndian.PutUint32(dos[0x3c:], 0x40)
	b.Write(dos)
	b.WriteString("PE\x00\x00")
	opt := pe.OptionalHeader64{Magic: 0x20b, Subsystem: subsystem, NumberOfRvaAndSizes: 16}
	binary.Write(&b, binary.LittleEndian, pe.FileHeader{
		Machine:              pe.IMAGE_FILE_MACHINE_AMD64,
		SizeOfOptionalHeader: uint16(binary.Size(opt)),
		Characteristics:      pe.IMAGE_FILE_EXECUTABLE_IMAGE,
	})
	binary.Write(&b, binary.LittleEndian, opt)
	if err := os.WriteFile(path, b.Bytes(), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestGUIExe(t *testing.T) {
	dir := t.TempDir()
	gui, cli, other := filepath.Join(dir, "RemoHop.exe"), filepath.Join(dir, "remohop-cli.exe"), filepath.Join(dir, "x")
	writePE(t, gui, pe.IMAGE_SUBSYSTEM_WINDOWS_GUI)
	writePE(t, cli, pe.IMAGE_SUBSYSTEM_WINDOWS_CUI)
	os.WriteFile(other, []byte("#!/bin/sh\n"), 0o755)
	if !guiExe(gui) {
		t.Error("a GUI program not recognised")
	}
	if guiExe(cli) {
		t.Error("a console program taken for a GUI one")
	}
	if guiExe(other) || guiExe(filepath.Join(dir, "missing")) {
		t.Error("not a program, or no file, taken for a GUI program")
	}
}
