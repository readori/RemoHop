# Remote printing

A host can have a printer named **RemoHop**. What is printed on it comes
out on the computer of the viewer connected to the host: the document, as
PDF, waits in the host until a viewer takes it with the print service and
prints, saves or opens it there. The code is `internal/svc/printq`.

- [Pieces](#pieces)
- [Linux and macOS: CUPS](#linux-and-macos-cups)
- [Windows: the IPP class driver](#windows-the-ipp-class-driver)
- [Security](#security)
- [Tests](#tests)
- [What is not covered](#what-is-not-covered)

## Pieces

1. **The printer's IPP server.** While the printer is installed, the host
   runs a small IPP server (RFC 8010, 8011) on 127.0.0.1, at
   `ipp://127.0.0.1:PORT/ipp/print/TOKEN`. `printer.json` in the host's
   config directory holds the port (picked at install, 20000 to 29999)
   and the token (128 random bits). The host reads that file every three
   seconds, so `install` and `remove` take effect in a running host. The
   server takes Print-Job with a PDF document and answers the operations
   a client asks around it (Validate-Job, Get-Printer-Attributes,
   Get-Job-Attributes, Get-Jobs, Cancel-Job). Every job is complete as
   soon as it arrives.
2. **The queue.** A folder of the config directory (`print-jobs`): the
   document and a small JSON description each. Only PDF is kept (it must
   have `%PDF-` in its first 1024 bytes), at most 20 documents of 100 MB,
   for three days.
3. **The print service** (`print`, in the `file` feature) lists the queue
   to a viewer, hands over a document and removes it when the viewer is
   done.
4. **`remohop host printer install|remove|status`** adds the printer to
   the computer's printing system, pointing at the IPP server.

The printing system turns what applications print into PDF and sends it
to the IPP server; nothing of RemoHop runs inside the printing system.

## On the viewer's side

The browser client's Desktop tab lists the documents and opens one in a
new tab, where the browser's PDF viewer prints it. The desktop app shows
the same page in a web view, which may have no PDF viewer (WebKitGTK on
Linux) and opens no tabs. Its in-process gateway therefore has
`web.Config.OpenDocument`: the page's poll says `here`, and Open posts
`print/open`, which hands the document to the app. The app writes it to
a folder of its own under `printed` in its config directory, readable
only by the user, and opens it as a double click would (`open`,
`xdg-open`, or the file association on Windows). It deletes such folders
a day later, when it opens the next document.

- Only a PDF gets there: the gateway checks for `%PDF-` in the first
  1024 bytes itself rather than trusting the host.
- The file name comes from the title, with only letters, digits and a
  few marks kept, at most 80 characters, and always ends in `.pdf`, so
  that a title like `setup.exe` cannot make the system run something.
  Names Windows keeps for devices (`CON`, `NUL` and so on) get a `_`.
- `OpenDocument` needs a loopback gateway without a login, so a gateway
  others log in to never opens anything on the computer it runs on.

## Linux and macOS: CUPS

`install` runs `lpadmin -p RemoHop -E -v ipp://127.0.0.1:PORT/... -P
remohop.ppd`, with a PPD that says the printer takes PDF, so CUPS turns
each job into PDF and its `ipp` backend sends it. Without the right to
manage printers `install` prints the `sudo lpadmin` command to run.

## Windows: the IPP class driver

Windows 11 and Windows Server 2025 come with an IPP class driver
("Microsoft IPP Class Driver") and a PowerShell way to add a printer
that uses it: `Add-Printer -Name RemoHop -IppURL ipp://127.0.0.1:PORT/...`.
Windows makes the printer's port itself (a "WSD" port of the WSD Port
Monitor, described as "IPP Port"), asks the printer what it can do, and
when an application prints, renders the job as PDF (the format the
printer prefers) and sends it with Print-Job. The same IPP server as on
Linux and macOS takes it. No driver or port monitor is shipped.

What Windows asks, seen on the `windows-2025` GitHub runner (Windows
Server 2025, 10.0.26100), with the user agent `wPrintWindowsDoc`:

- When the printer is added: Get-Printer-Attributes for
  `uri-authentication-supported`, `document-format-*`,
  `ipp-versions-supported`, `media-supported`, `media-type-supported`,
  `mopria-certified`, `printer-dns-sd-name`, `printer-firmware-*`,
  `printer-device-id`, `printer-info`, `printer-location`,
  `printer-make-and-model`, `printer-more-info`, `printer-name`,
  `printer-uri-supported`, `printer-uuid`, `uri-security-supported`.
  With only the attributes CUPS needs, Windows asked three times and
  `Add-Printer` failed with "The specified WSD or IPP print device was
  not found". With `printer-uuid`, `printer-device-id`, the paper sizes
  and the job options below it adds the printer.
- Before each job: the document formats, `mopria-certified`, then
  (with `document-format=application/pdf`) about 70 attributes: the
  paper database (`media-col-database`, `media-col-default`,
  `media-col-ready`, `media-size-supported`, margins, sources), `copies-*`,
  `sides-*`, `orientation-requested-*`, `print-quality-*`,
  `printer-resolution-*`, `print-color-mode-*`, `finishings-*`,
  `output-bin-*`, `pdf-k-octets-supported`, and others for raster
  printers, scaling and n-up; then `printer-state`. Then Validate-Job and
  Print-Job with `document-format=application/pdf`, `media-col`, `sides`,
  `print-color-mode`, `print-quality`, `orientation-requested`,
  `printer-resolution`, `output-bin`.

The server answers the identity, paper and job option attributes (not
the raster, scaling or n-up ones, which Windows does without). The job
options are accepted and
otherwise ignored: the document is PDF whatever they say, and the
viewer's own printer applies its own settings. `copies-supported` is 1
to 1, so that Windows does not ask the printer for copies it would not
make. The printer does not claim to be Mopria certified. Its
`printer-uuid` is a name-based UUID made from a hash of the address, so
it stays the same while the address does and says nothing of the token.

**`install` answers for the host.** Windows asks the printer while
`Add-Printer` runs, but the host may not be running then (on Linux
`lpadmin` does not contact the printer). So `install` on Windows starts
the IPP server itself for as long as `Add-Printer` runs, on the
printer's port. If the port is taken, it waits up to 10 seconds for an
IPP server that answers at the printer's address (a running host that
has read the new `printer.json`), and otherwise says the port is taken
by another program. A running host whose first start of the printer
failed because `install` held the port tries again every three seconds.

**PowerShell.** `install`, `remove` and `status` run Windows PowerShell
5.1 (`%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe`, by
its full path) with `-NoProfile -NonInteractive -Command` and a fixed
script. The values the scripts need (the printer's name, address and
description) reach them as environment variables (`$env:REMOHOP_...`);
nothing is spliced into a script. A script reports only the message of
its first error, and ends with `exit 0` (otherwise an error a command was
told to ignore, such as Get-Printer of a printer that is not there, makes
the exit status 1). `install` first checks that `Add-Printer` has
`-IppURL` and says which Windows can when it has not; it replaces a
printer named RemoHop that is already there, and removes that printer's
port when no other printer uses it; `remove` does the same; `status`
checks that Windows still has the printer. When `install` or `remove`
fails in a process that is not elevated, they say to run them again in a
terminal opened with "Run as administrator".

**The other way that works, and why it is not used.** The driver
"Microsoft Print To PDF" on a Standard TCP/IP port in RAW mode to
127.0.0.1 also delivers PDF: on the same runner, a RAW listener received
a 49 KB `%PDF-1.7` document less than a second after `Out-Printer`. It
would need a second listener in the host (RAW TCP has no path, so no
token), and a raw TCP listener on the loopback address is open to
anything that can connect there, a web page included: a page can send an
HTTP request with a body it chooses to any loopback port (a "no-cors"
POST of text/plain needs no preflight), and a listener that reads raw
bytes would take a PDF from that body unless it refused anything that
does not begin with `%PDF-` or a PJL header. The IPP class driver keeps
the one address, with its token, that the CUPS printer already uses, and
the checks it already has. A local file port in the queue folder was not
tried: the spooler (LocalSystem) would write into a user's private
config directory, and one file name for every job means jobs overwrite
each other.

## Security

- **Loopback only.** The IPP server listens on 127.0.0.1. The print
  spooler (LocalSystem on Windows) and CUPS connect to it there.
- **Web pages.** A page cannot send `Content-Type: application/ipp`
  without a CORS preflight, which the server never allows, and it would
  need the token in the path. The server refuses every other type and
  path.
- **Other users of the computer.** The printer is a printer of the
  computer: any of its users can print on it, as on any other printer,
  and what they print reaches the viewers of the host whose printer it
  is. Its address is not hidden from them either: `lpstat -v` shows it,
  and Windows keeps it in its printer settings, so they could also send
  documents to the address directly. Both only add documents to the
  queue; nobody but a viewer with the `file` feature takes them.
- **Which host.** The printer belongs to the host whose config directory
  `install` used. The Windows service (unattended access) has its own,
  `%ProgramData%\RemoHop`: `set REMOHOP_CONFIG_DIR=%ProgramData%\RemoHop &
  remohop host printer install`, elevated.

## Tests

- Everywhere: the queue, the IPP server (with a printer attributes check
  of what Windows needs), the encoding of collections, resolutions and
  ranges, `install`, `remove` and `status` on CUPS (a fake `lpadmin`) and
  on Windows (a fake PowerShell, with a check that the IPP server
  answered while "Windows" added the printer, that it is stopped after,
  and that install leaves a running host's server alone), and the host
  following `printer.json`.
- `TestWinPrinterE2E` (`REMOHOP_PRINT_E2E=1`, Windows, as an
  administrator), in the Windows leg of the CI job "mesh system setup":
  the host's printing part runs, `install` adds the printer to the
  runner's real spooler, `"..." | Out-Printer -Name RemoHop` prints with
  no window, the test waits for the document in the host's queue and
  checks that it is a PDF, then `remove` takes the printer away. It logs
  what Windows asked (without the token) and ends with a line `RESULT
  windows-printer PASS ...`; the CI step fails without it.

## What is not covered

- `install` without elevation: the runner is elevated, so whether a
  standard user can add the printer (and the hint said then) is checked
  with unit tests only.
- Windows 10, and Windows 11 before Add-Printer had `-IppURL`: `install`
  says it cannot, untested on such a system.
- What Windows does with a job printed while the host is not running is
  not tested.
- Printing from a Mac or Linux host is not exercised in CI.
- Opening a document with the system's PDF viewer from the desktop app
  is tested with the opener replaced; the real `open`, `xdg-open` and
  Windows file association are not run in CI.
