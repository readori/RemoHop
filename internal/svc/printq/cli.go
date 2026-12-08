package printq

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/hostd"
)

const hostUsage = `Usage: remohop host printer install|remove|status

Remote printing: a printer named RemoHop on this computer, whose documents
come out on the computer of the viewer connected to it.

  install  add the RemoHop printer to this computer's printing system
  remove   remove it; documents still waiting are kept for three days
  status   say whether it is installed and how many documents wait

What is printed on it waits in the host until a viewer takes it in the
Desktop tab, where it can be printed on the viewer's own printer, saved or
opened. Every viewer allowed the "file" feature can take it. A document
nobody takes is deleted after three days.

The printer sends PDF to the host on 127.0.0.1. On Linux and macOS it is a
CUPS printer; adding it takes the right to manage printers (a member of
the lpadmin group on most Linux systems, an administrator on macOS), and
without it install says which command to run as an administrator. On
Windows (11, or Server 2025) it is a printer with the IPP class driver
that comes with Windows; install and remove must run as an administrator.
The printer belongs to the host whose config directory the command uses:
for the Windows service, set REMOHOP_CONFIG_DIR=%ProgramData%\RemoHop.`

func init() {
	hostd.RegisterSubcommand("printer", runHostPrinter)
}

func runHostPrinter(ctx context.Context, env *cli.Env, args []string) int {
	fs := cli.NewFlagSet(env, "host printer", hostUsage)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cli.ExitOK
		}
		return cli.ExitUsage
	}
	if fs.NArg() != 1 {
		env.Errorf("host printer: say install, remove or status (see `remohop host printer --help`)")
		return cli.ExitUsage
	}
	dir, err := config.Dir()
	if err != nil {
		env.Errorf("host printer: %v", err)
		return cli.ExitError
	}
	switch fs.Arg(0) {
	case "install":
		return install(ctx, env, dir)
	case "remove":
		return remove(ctx, env, dir)
	case "status":
		return status(ctx, env, dir)
	}
	env.Errorf("host printer: unknown command %q (see `remohop host printer --help`)", fs.Arg(0))
	return cli.ExitUsage
}

// lpadmin runs lpadmin; the tests replace it.
var lpadmin = lpadminCmd

func lpadminCmd(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "lpadmin", args...).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

// goos is the system the printer is added to; the tests change it.
var goos = runtime.GOOS

func install(ctx context.Context, env *cli.Env, dir string) int {
	c, err := LoadConfig(dir)
	if err != nil {
		env.Errorf("host printer: %v", err)
		return cli.ExitError
	}
	if c == nil {
		nc, err := newConfig()
		if err != nil {
			env.Errorf("host printer: %v", err)
			return cli.ExitError
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			env.Errorf("host printer: %v", err)
			return cli.ExitError
		}
		if err := saveConfig(dir, nc); err != nil {
			env.Errorf("host printer: %v", err)
			return cli.ExitError
		}
		c = &nc
	}
	if goos == "windows" {
		return installWindows(ctx, env, dir, c)
	}
	ppd := filepath.Join(dir, "remohop.ppd")
	if err := os.WriteFile(ppd, []byte(ppdFile), 0o644); err != nil {
		env.Errorf("host printer: %v", err)
		return cli.ExitError
	}
	args := []string{"-p", PrinterName, "-E", "-v", c.URI(), "-P", ppd,
		"-D", "RemoHop", "-L", printerInfo, "-o", "printer-is-shared=false"}
	if err := lpadmin(ctx, args...); err != nil {
		env.Errorf("host printer: could not add the printer: %v", err)
		fmt.Fprintf(env.Stderr, "Run this as an administrator, then `remohop host printer status`:\n  sudo lpadmin %s\n", shellJoin(args))
		return cli.ExitError
	}
	fmt.Fprintf(env.Stdout, "Added the printer %s. What is printed on it goes to the viewer connected to this computer.\n", PrinterName)
	fmt.Fprintln(env.Stdout, "The host (remohop host, or the RemoHop app) must be running to take documents.")
	return cli.ExitOK
}

func remove(ctx context.Context, env *cli.Env, dir string) int {
	c, err := LoadConfig(dir)
	if err != nil {
		env.Errorf("host printer: %v", err)
		return cli.ExitError
	}
	if c == nil {
		fmt.Fprintln(env.Stdout, "The RemoHop printer is not installed.")
		return cli.ExitOK
	}
	if goos == "windows" {
		if err := winRemove(ctx); err != nil {
			env.Errorf("host printer: could not remove the printer: %v", err)
			if !elevated() {
				fmt.Fprintln(env.Stderr, adminHint("remove"))
			}
			return cli.ExitError
		}
	} else if err := lpadmin(ctx, "-x", PrinterName); err != nil {
		env.Errorf("host printer: could not remove the printer: %v", err)
		fmt.Fprintf(env.Stderr, "Run this as an administrator, then `remohop host printer remove` again:\n  sudo lpadmin -x %s\n", PrinterName)
		return cli.ExitError
	}
	if err := os.Remove(filepath.Join(dir, ConfigFile)); err != nil {
		env.Errorf("host printer: %v", err)
		return cli.ExitError
	}
	os.Remove(filepath.Join(dir, "remohop.ppd"))
	fmt.Fprintf(env.Stdout, "Removed the printer %s.\n", PrinterName)
	return cli.ExitOK
}

func status(ctx context.Context, env *cli.Env, dir string) int {
	c, err := LoadConfig(dir)
	if err != nil {
		env.Errorf("host printer: %v", err)
		return cli.ExitError
	}
	if c == nil {
		fmt.Fprintln(env.Stdout, "The RemoHop printer is not installed: `remohop host printer install` adds it.")
	} else if goos != "windows" {
		fmt.Fprintf(env.Stdout, "The RemoHop printer is installed, at %s.\n", c.URI())
	} else if ok, err := winInstalled(ctx); err != nil {
		env.Errorf("host printer: cannot ask Windows about its printers: %v", err)
		return cli.ExitError
	} else if ok {
		fmt.Fprintf(env.Stdout, "The RemoHop printer is installed, at %s.\n", c.URI())
	} else {
		fmt.Fprintf(env.Stdout, "Windows has no printer named %s any more: `remohop host printer install` adds it again.\n", PrinterName)
	}
	q, err := OpenQueue(filepath.Join(dir, QueueDir))
	if err != nil {
		env.Errorf("host printer: %v", err)
		return cli.ExitError
	}
	switch n := len(q.List()); n {
	case 0:
		fmt.Fprintln(env.Stdout, "No documents are waiting for a viewer.")
	case 1:
		fmt.Fprintln(env.Stdout, "1 document is waiting for a viewer.")
	default:
		fmt.Fprintf(env.Stdout, "%d documents are waiting for a viewer.\n", n)
	}
	return cli.ExitOK
}

// installWindows adds the printer to the Windows print spooler. Windows
// asks the printer what it can do while it adds it, so the printer's IPP
// server must answer then: the host's, if it runs, else one this command
// runs for the time being.
func installWindows(ctx context.Context, env *cli.Env, dir string, c *Config) int {
	q, err := OpenQueue(filepath.Join(dir, QueueDir))
	if err != nil {
		env.Errorf("host printer: %v", err)
		return cli.ExitError
	}
	if stop, err := serveIPP(c, q, slog.New(slog.DiscardHandler)); err == nil {
		defer stop()
	} else if !waitIPP(ctx, c, 10*time.Second) {
		env.Errorf("host printer: the printer's port %d on 127.0.0.1 is taken by another program", c.Port)
		return cli.ExitError
	}
	if err := winInstall(ctx, c); err != nil {
		env.Errorf("host printer: could not add the printer: %v", err)
		if !elevated() {
			fmt.Fprintln(env.Stderr, adminHint("install"))
		}
		return cli.ExitError
	}
	fmt.Fprintf(env.Stdout, "Added the printer %s. What is printed on it goes to the viewer connected to this computer.\n", PrinterName)
	fmt.Fprintln(env.Stdout, "The host (remohop host, or the RemoHop app) must be running to take documents.")
	return cli.ExitOK
}

func adminHint(cmd string) string {
	return "Managing printers on Windows takes an administrator: open a terminal with \"Run as administrator\" and run `remohop host printer " + cmd + "` there."
}

// waitIPP waits until the printer's IPP server answers, for at most d.
func waitIPP(ctx context.Context, c *Config, d time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	for {
		if ippAnswers(ctx, c) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// ippAnswers says whether the printer's IPP server answers at its address.
func ippAnswers(ctx context.Context, c *Config) bool {
	req := []byte{1, 1, opGetPrinterAttribute >> 8, opGetPrinterAttribute & 0xff, 0, 0, 0, 1, tagOperation}
	req = appendAttr(req, tagCharset, "attributes-charset", "utf-8")
	req = appendAttr(req, tagLanguage, "attributes-natural-language", "en")
	req = append(req, tagEnd)
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(c.Port)+c.Path(), bytes.NewReader(req))
	if err != nil {
		return false
	}
	hr.Header.Set("Content-Type", "application/ipp")
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(hr)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	m, err := readMessage(bufio.NewReader(resp.Body))
	return err == nil && m.code == statusOK
}

// shellJoin quotes args for a POSIX shell.
func shellJoin(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		if a != "" && strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:=") == "" {
			q[i] = a
			continue
		}
		q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(q, " ")
}

// ppdFile describes the printer to CUPS: it takes PDF, which CUPS makes
// from whatever is printed, at any of the usual paper sizes.
const ppdFile = `*PPD-Adobe: "4.3"
*FormatVersion: "4.3"
*FileVersion: "1.0"
*LanguageVersion: English
*LanguageEncoding: ISOLatin1
*PCFileName: "REMOHOP.PPD"
*Manufacturer: "RemoHop"
*Product: "(RemoHop)"
*ModelName: "RemoHop"
*ShortNickName: "RemoHop"
*NickName: "RemoHop remote printer"
*PSVersion: "(3010.000) 0"
*LanguageLevel: "3"
*ColorDevice: True
*DefaultColorSpace: RGB
*FileSystem: False
*Throughput: "1"
*LandscapeOrientation: Plus90
*TTRasterizer: Type42
*cupsVersion: 2.2
*cupsFilter2: "application/vnd.cups-pdf application/pdf 0 -"
*OpenUI *PageSize/Media Size: PickOne
*OrderDependency: 10 AnySetup *PageSize
*DefaultPageSize: A4
*PageSize A4/A4: "<</PageSize[595 842]/ImagingBBox null>>setpagedevice"
*PageSize Letter/US Letter: "<</PageSize[612 792]/ImagingBBox null>>setpagedevice"
*PageSize Legal/US Legal: "<</PageSize[612 1008]/ImagingBBox null>>setpagedevice"
*PageSize A3/A3: "<</PageSize[842 1191]/ImagingBBox null>>setpagedevice"
*PageSize A5/A5: "<</PageSize[420 595]/ImagingBBox null>>setpagedevice"
*CloseUI: *PageSize
*OpenUI *PageRegion/Media Size: PickOne
*OrderDependency: 10 AnySetup *PageRegion
*DefaultPageRegion: A4
*PageRegion A4/A4: "<</PageSize[595 842]/ImagingBBox null>>setpagedevice"
*PageRegion Letter/US Letter: "<</PageSize[612 792]/ImagingBBox null>>setpagedevice"
*PageRegion Legal/US Legal: "<</PageSize[612 1008]/ImagingBBox null>>setpagedevice"
*PageRegion A3/A3: "<</PageSize[842 1191]/ImagingBBox null>>setpagedevice"
*PageRegion A5/A5: "<</PageSize[420 595]/ImagingBBox null>>setpagedevice"
*CloseUI: *PageRegion
*DefaultImageableArea: A4
*ImageableArea A4/A4: "0 0 595 842"
*ImageableArea Letter/US Letter: "0 0 612 792"
*ImageableArea Legal/US Legal: "0 0 612 1008"
*ImageableArea A3/A3: "0 0 842 1191"
*ImageableArea A5/A5: "0 0 420 595"
*DefaultPaperDimension: A4
*PaperDimension A4/A4: "595 842"
*PaperDimension Letter/US Letter: "612 792"
*PaperDimension Legal/US Legal: "612 1008"
*PaperDimension A3/A3: "842 1191"
*PaperDimension A5/A5: "420 595"
*DefaultFont: Courier
*Font Courier: Standard "(002.004S)" Standard ROM
`
