package printq

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The printer on a Windows host: a printer of the Windows print spooler
// that uses the IPP class driver Windows comes with ("Microsoft IPP Class
// Driver") and sends what is printed, as PDF, to the same IPP server on
// 127.0.0.1 that CUPS uses on Linux and macOS. Nothing is installed but
// the printer itself: no driver, no port monitor.
//
// Windows makes the printer's port (a "WSD" port of the WSD Port Monitor,
// described as "IPP Port") itself, and asks the printer what it can do
// both when it is added and before each job: see ippServer.printerAttrs.
//
// The printer is managed with the PrintManagement module of Windows
// PowerShell. Add-Printer takes -IppURL on Windows 11 and Windows Server
// 2025; on an older Windows install says that it cannot. The scripts are
// fixed text: the values they need (the printer's name and address) reach
// them as environment variables, never spliced into the script.

// psRun runs a Windows PowerShell script with extra environment variables
// and returns what it wrote to its standard output; on failure the error
// is the message the script wrote to its error output. The tests replace
// it.
var psRun = psRunCmd

// elevated says whether this process runs as an administrator; the tests
// replace it.
var elevated = processElevated

func psRunCmd(ctx context.Context, script string, env []string) (string, error) {
	cmd := exec.CommandContext(ctx, powershellExe(), "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return stdout.String(), errors.New(msg)
		}
		return stdout.String(), err
	}
	return stdout.String(), nil
}

// powershellExe is Windows PowerShell 5.1, by its full path so that no
// other powershell.exe on the PATH is run as an administrator.
func powershellExe() string {
	if root := os.Getenv("SystemRoot"); root != "" {
		return filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	}
	return "powershell.exe"
}

// psPrologue makes a script stop at the first error and report only its
// message, on the error output, with exit status 1. The scripts end with
// "exit 0": otherwise an error a command was told to ignore (Get-Printer
// of a printer that is not there) would still make the status 1.
const psPrologue = `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
trap { [Console]::Error.WriteLine($_.Exception.Message); exit 1 }
`

// winRemoveOld removes the printer $env:REMOHOP_PRINTER, if there is one,
// and then its port if no other printer uses it.
const winRemoveOld = `$old = Get-Printer -Name $env:REMOHOP_PRINTER -ErrorAction SilentlyContinue
if ($old) {
  Remove-Printer -Name $env:REMOHOP_PRINTER
  $port = $old.PortName
  if ($port -and -not (Get-Printer | Where-Object { $_.PortName -eq $port })) {
    Remove-PrinterPort -Name $port -ErrorAction SilentlyContinue
  }
}
`

// winInstallScript adds the printer $env:REMOHOP_PRINTER at the IPP
// address $env:REMOHOP_PRINTER_URL, replacing one of the same name.
const winInstallScript = psPrologue + `if (-not (Get-Command Add-Printer).Parameters.ContainsKey('IppURL')) {
  throw 'this Windows cannot add an IPP printer (Add-Printer has no -IppURL); Windows 11 and Windows Server 2025 can'
}
` + winRemoveOld + `Add-Printer -Name $env:REMOHOP_PRINTER -IppURL $env:REMOHOP_PRINTER_URL
Set-Printer -Name $env:REMOHOP_PRINTER -Comment $env:REMOHOP_PRINTER_INFO -Shared $false
exit 0
`

// winRemoveScript removes the printer $env:REMOHOP_PRINTER, if there is
// one.
const winRemoveScript = psPrologue + winRemoveOld + "exit 0\n"

// winStatusScript writes "yes" if the printer $env:REMOHOP_PRINTER
// exists, "no" if not.
const winStatusScript = psPrologue + `if (Get-Printer -Name $env:REMOHOP_PRINTER -ErrorAction SilentlyContinue) { 'yes' } else { 'no' }
exit 0
`

// printerInfo is the printer's description, in CUPS and in Windows.
const printerInfo = "Prints on the computer you connect from"

func winEnv(c *Config) []string {
	env := []string{"REMOHOP_PRINTER=" + PrinterName, "REMOHOP_PRINTER_INFO=" + printerInfo}
	if c != nil {
		env = append(env, "REMOHOP_PRINTER_URL="+c.URI())
	}
	return env
}

func winInstall(ctx context.Context, c *Config) error {
	_, err := psRun(ctx, winInstallScript, winEnv(c))
	return err
}

func winRemove(ctx context.Context) error {
	_, err := psRun(ctx, winRemoveScript, winEnv(nil))
	return err
}

// winInstalled says whether the Windows printer exists.
func winInstalled(ctx context.Context) (bool, error) {
	out, err := psRun(ctx, winStatusScript, winEnv(nil))
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) == "yes", nil
}
