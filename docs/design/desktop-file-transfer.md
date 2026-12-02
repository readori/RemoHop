# Remote desktop: files by drag and drop and by copy and paste

Status: implemented in the web console (`internal/web/assets/desktop.js`,
`xfer.js`, `internal/web/clipfiles.go`) and the host's clipboard service
(`internal/svc/clip/files.go`, service `clip.files`). What still needs a real
Windows or Mac is listed under [Testing](#testing).

## The problem

Users who compare RemoHop with other remote-desktop tools ask most often for
two things that the console's Desktop tab cannot do:

- drop files from their own computer onto the remote screen, and
- copy files in Finder or Explorer on one side and paste them on the other.

The console has a Files tab with an upload drop zone and a file browser, and
the standalone viewer (`remohop <ID> desktop`) takes dropped files into the
host's Downloads folder. The console's picture takes nothing: a file dropped
on it is opened by the browser, and Ctrl+V goes to the host as a key, where
the host's clipboard holds only text or an image.

## What the user sees

1. **Drop.** Files and folders dropped on the picture go to the host user's
   **Downloads** folder, with a progress row per file (the Files tab's rows)
   in a small panel on the picture. When it is done, the panel says where
   they went, with "Show in Files", which opens the Files tab there.
2. **Paste to the host.** With files copied on this computer, the paste
   shortcut (Ctrl+V, ⌘V, Shift+Insert) in the picture uploads them to a
   staging folder on the host and puts them on the host's clipboard as files.
   The panel then says "Paste them into a folder on the host". Pasting text
   works as before: when the clipboard has no files, the shortcut goes to the
   host unchanged.
3. **Copy from the host.** When files are copied on the host, the toolbar
   shows "Copied on host: N files". It opens a list with Download for each
   file and Download all. Nothing is downloaded until the user asks.

Without the session's `file` feature nothing is transferred. A drop or paste
says why. When the host's owner did not give files to this session (a device
the desktop app lets only watch), it offers "Request file access" (the same
`access` call as Request control). When the owner switched files off on the
host for everyone (`remohop config feature file off`, the gateway's
`feature_off`), asking cannot help, so it says only that. The copy
offer never appears, because the host does not tell such a session what its
clipboard holds. In a session the user chose to only watch, drop and paste
say so and send nothing, as in the standalone viewer.

## Why Downloads

The drop goes to Downloads, not the Desktop:

- It is where the standalone viewer, `remohop cp` to a bare host and the
  phone apps already put received files. The host finds it with the file
  service's `userdir` call: the Windows known folder (it follows a moved
  Downloads), the XDG user directory on Linux, `REMOHOP_DOWNLOADS_DIR` when
  set, and it creates the folder when it is missing.
- A Desktop folder that OneDrive or iCloud syncs would upload everything
  dropped, and a full Desktop hides what arrived among the icons.
- A server without a desktop has no Desktop folder, and on a host where the
  folder cannot be found the call fails rather than guessing.

The panel names the folder, so the user knows where to look. A file whose
name is taken is saved as "name (1)", never overwritten.

## Limits

The same as the Files tab's uploads: one upload request per file through
`files/upload`, streamed to the host in 1 MiB chunks, nothing kept on the
gateway, and the host's own checks (the grant's roots, protected folders).
For folders, which the Files tab cannot take, the walk stops at 10,000
entries or 32 levels, and the panel says what was left out. Empty folders
are created. Links are not followed: the browser gives the files they point
at.

## Paste: what browsers give

The page reads files from the `paste` event's `clipboardData.files` (and
`items[i].webkitGetAsEntry()` for folders, where the browser has it). The
picture's key handler normally cancels every key, which would also cancel
the paste, so for the paste shortcut it lets the browser go ahead and holds
the key back for one task: if the `paste` event brings files, the key never
reaches the host; otherwise it is sent as before.

| Browser or web view | Files in `clipboardData.files` |
| --- | --- |
| Chrome, Edge (Windows, macOS) | yes, from Explorer and Finder |
| WebView2 (desktop app on Windows) | yes, it is Chromium |
| Chrome (Linux) | yes, from file managers that offer `text/uri-list` |
| Firefox (Windows, macOS, Linux) | yes on Windows and macOS; Linux varies |
| Safari, WKWebView (macOS desktop app) | files copied in Finder; needs checking |
| WebKitGTK (Linux desktop app) | usually only the paths as text, so no |
| iOS (WKWebView), Android WebView | no file clipboard to speak of; no |

Where no files come, nothing changes: the shortcut reaches the host as
before, and dropping or the Files tab still work.

## Host: files on the clipboard

The clipboard service gets a second service, `clip.files`, registered under
the `file` feature (`perm.Register`), so a host whose owner has not allowed
files refuses it like any file stream. Under a grant it is refused too: its
paths are not checked against the grant's roots, and the Files tab serves
grants already. Requests:

- `stage`: a new, empty folder in the host user's temporary directory
  (`remohop-paste/<random>`). Folders older than a day are removed then.
- `set` `{paths}`: put these files (at most 1,000, absolute, existing) on
  the clipboard as files.
- `watch`: a stream of `{files}` messages, one each time the clipboard's
  list of files changes (not for what was on it already, and not for files
  in the staging folder, which this session put there). Each file has its
  path, name, size and whether it is a folder.

The backends, beside the text and image code they extend:

| Host | Write | Read |
| --- | --- | --- |
| Windows | `Clipboard.SetFileDropList` (CF_HDROP) through PowerShell | `GetFileDropList` |
| macOS | `NSPasteboard writeObjects:` with file `NSURL`s through `osascript -l JavaScript` | `readObjectsForClasses:` file URLs only |
| Linux X11 | `xclip -t text/uri-list` | `text/uri-list` or `x-special/gnome-copied-files` |
| Linux Wayland | `wl-copy --type text/uri-list` | `wl-paste --type text/uri-list` |
| no desktop | the virtual clipboard keeps the list | likewise |

`xsel` offers no types, so with only `xsel` the host says it cannot hold
files. On Linux, file managers that read only the GNOME type (older
Nautilus, some others) do not paste a `text/uri-list` clipboard; xclip can
offer one type at a time.

`watch` reads the clipboard every 1.5 s, which runs the helper (PowerShell
on Windows) each time. The page asks for it only while the Desktop tab shows
(`{"type":"host_files","on":true}` on the desktop WebSocket) and stops when
the page is hidden, so an idle console costs the host nothing.

## Gateway

- `GET files/dest?c` → `{dir, sep}`: the host's Downloads folder.
- `POST files/clip/stage {c}` → `{dir, sep}`; `POST files/clip/set {c,
  paths}`.
- The desktop WebSocket takes `host_files{on}` and sends
  `{"type":"host_files","files":[...]}` or, once, `{"type":"host_files",
  "error","code"}` (for example `feature_off`). Names are sanitised for
  display as in the Files tab; downloads use `files/download` with a ticket.

## Testing

Covered here: the service and its virtual clipboard (Go tests, with the
race detector), the gateway calls against a host in the same process, the
`text/uri-list` and GNOME formats, the X11 backend with Xvfb and xclip where
installed, and the page in headless Chromium: a drop with a folder, a paste
with files, a paste with text only (the key still reaches the host), the
copy offer and its downloads, and a session without the `file` feature.

Needs a real machine:

- Windows host: SetFileDropList from the host daemon, then Ctrl+V in
  Explorer; GetFileDropList after copying in Explorer. The unattended
  service runs in session 0 and cannot reach the user's clipboard at all
  (as for text today).
- macOS host: the JXA scripts, Finder paste, and whether a LaunchAgent may
  use the pasteboard; reading Downloads may need the Files and Folders
  permission for the host.
- The paste event with files in Edge or WebView2 on Windows, Safari and
  the desktop app's WKWebView on macOS (⌘V may go to the app's Edit menu
  first), and Firefox.
- Folder drops from Explorer and Finder.
