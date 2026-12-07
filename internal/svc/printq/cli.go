package printq

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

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

The printer is a CUPS printer (Linux and macOS) that sends PDF to the host
on 127.0.0.1. Adding it takes the right to manage printers: a member of the
lpadmin group on most Linux systems, an administrator on macOS. Without it,
install says which command to run as an administrator.`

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

func install(ctx context.Context, env *cli.Env, dir string) int {
	if runtime.GOOS == "windows" {
		env.Errorf("host printer: remote printing from a Windows host is not available yet")
		return cli.ExitError
	}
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
	ppd := filepath.Join(dir, "remohop.ppd")
	if err := os.WriteFile(ppd, []byte(ppdFile), 0o644); err != nil {
		env.Errorf("host printer: %v", err)
		return cli.ExitError
	}
	args := []string{"-p", PrinterName, "-E", "-v", c.URI(), "-P", ppd,
		"-D", "RemoHop", "-L", "Prints on the computer you connect from", "-o", "printer-is-shared=false"}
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
	if err := lpadmin(ctx, "-x", PrinterName); err != nil {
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

func status(_ context.Context, env *cli.Env, dir string) int {
	c, err := LoadConfig(dir)
	if err != nil {
		env.Errorf("host printer: %v", err)
		return cli.ExitError
	}
	if c == nil {
		fmt.Fprintln(env.Stdout, "The RemoHop printer is not installed: `remohop host printer install` adds it.")
	} else {
		fmt.Fprintf(env.Stdout, "The RemoHop printer is installed, at %s.\n", c.URI())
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
