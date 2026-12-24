# Desktop app

[中文](../zh/desktop-app.md)

One window to connect to your other computers and to let someone connect to this one, on Windows, macOS and Linux. It is `RemoHop.exe`, `RemoHop.app` and `remohop-app` in the downloads ([Install](install.md#desktop-app)), and `remohop app` from a terminal.

| Home | Someone asks to connect |
|---|---|
| ![Home with this computer's ID and temporary password, and the counts of who is connected and waiting](../img/desktop-computer-en.png) | ![The connection request: new device, scam warning, view only unless ticked](../img/desktop-request-en.png) |

| Connect | A computer open in the window |
|---|---|
| ![Connect with a saved computer that is online](../img/desktop-connect-en.png) | ![A connected computer open in the window, with the Desktop, Terminal, Files, Clipboard and Info tabs](../img/desktop-host-tab-en.png) |

The sidebar on the left has **Home**, **Connect** and **Sessions**, then every computer open in the window, then **Guide**, **Settings** and this computer's status. In a narrow window, or with the button beside the logo, it folds into a column of icons.

**Guide** is the app's own user guide, in the app's language and available offline: getting started on each system, connecting, letting others connect, the remote desktop, Quick Support and what to do about common messages. F1 opens it, and so does *More in the guide* in the box that each ⓘ in the app opens. The screens themselves carry no fine print: an explanation stays behind its ⓘ until you click it.

## First start

The app asks for the language (or follows the system) and the **rendezvous server**, the service that introduces computers to each other by ID: the official one (`signal.remohop.com`), your own ([Self-hosting](self-hosting.md)), or none for now. Without a server you connect by address (`host:port`), and this computer is reachable by address on its own network. Settings changes the choice later; it is the same setting as `remohop config set signal`.

A box on that page lets others connect at once. Otherwise incoming connections stay off until you switch them on. The first time they are on, Windows Firewall asks about network access: **Allow access** lets other computers on this network find this one; without it, connecting by ID usually still works.

## Connect

Type a 9-digit ID, a name you gave a computer, or `host:port`, or pick one of **Saved computers** (the ones you connected to or paired with, and your account's devices), each with whether it is online. Its menu (⋮) renames it, forgets it, saves its Wake-on-LAN MAC address and wakes it. Computers saved for you by something else, such as your team's devices, are listed under its heading after the others, with a line about each.

**On this network** lists the computers on the same local network that run RemoHop with incoming connections on (or `remohop host`, or quick support), found without any server: their name, address, ID if they have one and key fingerprint, and whether they are saved here. **Connect** opens the address. The list is refreshed every few seconds while Connect is shown, and not at all otherwise. A computer that claims the ID of a saved one but has another key is marked **Key changed**: it may be an impostor. When nothing answers, the ⓘ beside it says why that may be: a computer answers only while RemoHop runs on it with incoming connections on and its firewall lets RemoHop through (on Windows, on a network it treats as public, it may not answer at all). This computer is found the same way by the others while incoming connections are on; `remohop config lan-discovery off` stops that ([Find hosts on this network](quick-start.md#find-hosts-on-this-network)).

Each computer opens **in the window**, listed in the sidebar under *Open computers*, with the familiar Desktop, Terminal, Files, Clipboard and Info tabs ([remote desktop](remote-desktop.md), [browser client](web-gateway.md)). It asks for the password if nothing is remembered for it. With **Remember this computer** ticked, the app pairs with it, or, where the computer does not pair (quick support, another desktop app), saves its password on this device and logs in with it next time, until the password changes. The eye button in the field shows what you typed; in **Saved computers**, ⋮ shows or deletes a saved password. ⧉ moves the computer into a window of its own; × disconnects and closes it. **Home** also has a *Quick connect* field and the computers seen online most recently. A connection that drops (sleep, a new network) comes back by itself.

## Home: this computer

- **Allow incoming connections.** Off at first. On, Home shows this computer's **ID** and a **temporary password** (new on every start; "New" replaces it at once) with Copy buttons.
- **Screen sharing needs ffmpeg** on this computer. Without it, Home says so while incoming connections are on (files and commands still work), and on Windows and macOS offers **Install screen sharing component**: one click downloads a build pinned in RemoHop, checks its SHA-256 and shows the progress. See [Screen sharing and ffmpeg](remote-desktop.md#screen-sharing-and-ffmpeg).
- **Every connection asks.** A dialog comes to the front over any page: who asks (the name it gave itself, or "Unnamed device" with the start of its key when it gave none; its key, its address), whether it is a **new device**, and for new devices a warning: *someone who calls saying they are from support, your bank or the police and asks you to install remote software is a scammer.* An allowed device **only sees the screen** unless you tick *Control the mouse and keyboard* or *Transfer files and use the clipboard*. A request nobody answers is refused after a minute. Where the system keeps a program in the background from coming to the front (Windows), its task bar button flashes until you look. While the window is hidden in the tray, a system notification says who asks (Windows; macOS, where the app asks once for permission to send notifications and a click on one shows the window; Linux desktops with a notification service). *Remember this device* lets it in next time with the same access, without asking, while incoming connections are on; remembered devices are listed with a Forget button.
- **Sessions** shows the requests waiting for an answer (with the time each has left), and **Connected now** lists each device with switches for Control and Files, which apply at once (a withdrawn permission ends what was open with it), and Disconnect. A device that only watches can ask for more from its side; that is a new question here. Sessions shows a red dot in the sidebar, and a small **banner stays on top of all windows** while anyone is connected, with a Disconnect button. It starts in the bottom-right corner of the screen; if it is in the way (it covers the tray area, which the person controlling may need), drag it towards another corner and let go: it moves to that corner. A few seconds after it opens it folds itself into a narrow tab on the edge of the screen, marked **«** with a red dot (not while the pointer is over it); the **–** button folds it at once, and a click on the tab opens it again, for a few seconds more. A device that was not connected before opens it again, to show who it is. The app remembers the corner for the next connection. With **unattended access** on, the background service serves this computer and asks nobody: the app then shows the same banner for the devices connected through the service and says from the tray who connected. Its Disconnect needs an administrator on Windows.
- **Unattended access** makes this computer reachable without anyone at it, from start-up, with a strong password you choose (at least 12 characters, three kinds). It installs RemoHop as a service ([`remohop service install`](quick-start.md)): on Windows the RemoHop service, which can also show the sign-in screen and UAC prompts; on macOS and Linux a service of your user account. Its switch on **Home** is green while it is on and red while it is off. While the service runs it is what serves this computer: Home says *Served by the RemoHop service* with the service's ID, and the app does not run a host of its own beside it, so the computer has one ID that stays the same whether the app is open or not (on Windows the service has its own ID, not the one the app showed before; the app reads it without asking for an administrator). The **Unattended ID** and **Unattended password** are under **Settings > Unattended ID and password**, the password hidden until **Show** (and hidden again after a minute); **Connections** lists who is connected through it (with Disconnect) and **Change password** replaces the password. The app itself never runs as administrator: on Windows, where the service's state belongs to the administrators, each of these steps (turning it on or off, showing the password, looking at its connections, disconnecting, a new password) asks Windows for an administrator at that moment. On Windows the service cannot use your copy of ffmpeg, so turning it on also installs a verified copy for the service when it has none, and **Install screen sharing component** does so too while it is on (see [Screen sharing and ffmpeg](remote-desktop.md#screen-sharing-and-ffmpeg)). The service uses the rendezvous server chosen in the app when it was turned on, and the key pinned for it (`signal-pin`). If you choose another server or pin another key later, on macOS and Linux the app restarts the service with it; on Windows the service keeps the old one until it is updated, which Unattended access and **Settings › Rendezvous server** say, with **Update the service** (one administrator prompt; nothing changes without it).

## Settings

The rendezvous server, the language (Chinese, English or the system's), light or dark (or the system's), and **Start automatically** (RemoHop starts in the tray when you sign in, without its window).

**Support › Diagnostic logs › Export** saves a diagnostic report to the Downloads folder: a text file with the app's version, the system, its state and the end of its log, with passwords, tokens and keys removed (IDs, names and addresses stay). It goes nowhere unless you send it. With unattended access on, Export first offers to include the end of the unattended-access service's log too (the same redaction): on Windows that log is readable by administrators only, so including it asks for one (one UAC prompt); if the prompt is cancelled, the report is saved without it and says so.

## Updates

Once a day, and shortly after it starts, the app reads the newest version number from `https://remohop.com/version.json` (the request carries no identifier). When there is a newer release, a bar above the page says so, with **Download** (the download page), **What's new** (the release notes) and × to skip that version. Installed with Homebrew, Scoop, winget or Snap, the bar shows the upgrade command instead (`brew upgrade --cask remohop-quick`, `scoop update remohop`, `winget upgrade RemoHop.RemoHop`, `sudo snap refresh remohop`); from a .deb or .rpm, the system's package manager upgrades it. A copy downloaded from the website, in a folder you can write to, also gets **Upgrade now**: the app downloads the new version from GitHub, accepts it only if the release's signed checksums (an Ed25519 key built into RemoHop) match it, and on macOS only if it is signed by the RemoHop developer, then replaces itself and restarts. It does not upgrade while someone is connected to this computer. From the Microsoft Store, the Store updates it.

**Settings > Updates** switches the daily check off and has **Check now**. Administrators can switch it off for everyone with the environment variable `REMOHOP_NO_UPDATE_CHECK=1`, which also switches off automatic installs.

### Install updates automatically

**Settings > Updates > Install updates automatically** is off until you turn it on (there, or with **Always install automatically** in the update bar). With it on, a copy that can use **Upgrade now** also installs new versions by itself:

- When a check (the daily one or **Check now**) finds a newer release that you did not skip, the app downloads it right away in the background and checks it exactly as **Upgrade now** does: the release's signed checksums, and on macOS the developer's signature. A release that does not check out is never installed. The new program waits next to the old one; nothing is replaced yet.
- It is put in place, and the app restarts into it, only when nothing is going on for a minute: nobody connected to this computer, no connection request waiting, no computer open in a tab or window here (file transfers run inside those connections), no ffmpeg download and no administrator step under way. The app looks every minute and whenever something changes. It restarts in the tray if its window was there.
- If that moment never comes, the new version is put in place when you quit RemoHop, so the next start is the new version. Just before, the downloaded program is checked once more.
- The new version says **Updated to vX.Y.Z** once.
- A download that fails is shown under **Version** in Settings and tried again at the next check, with no other notice. Skipping the version, or switching the setting off, removes what was downloaded.

The switch cannot be turned on, and its ⓘ says why, for a copy installed by a package manager (Homebrew, Scoop, winget, Snap, .deb, .rpm, Nix, the Microsoft Store: update it there, for example `scoop update remohop`), a copy in a folder you cannot write to (move it to a folder of your own, or use **Download**), quick support, a build without update keys, and when `REMOHOP_NO_UPDATE_CHECK` is set. Each step is written to the app's log (`desktop.log` in the config directory).

### Unattended access after an update

On Windows the unattended-access service runs its own copy of RemoHop, `%ProgramFiles%\RemoHop\RemoHop-service.exe` (versions before 1.0.18 named it `remohop.exe`; updating the service renames it), which only administrators can change, so updating the app does not update it. When that copy is older than the app, the update bar offers **Update the unattended-access service too**: one Windows administrator prompt, then the service is stopped, given the new program and started again, with its ID, password and pairings kept. If the service's ffmpeg is a copy RemoHop downloaded from another build than the new version pins, the same step replaces it after the service is back (unattended access shows *Working…* until then); the old copy is used until the new one is in place. Nothing happens without that click. (`remohop service install --unattended` from an elevated prompt does the same, apart from ffmpeg: `remohop ffmpeg install --service` replaces that.)

On macOS and Linux the service (a LaunchAgent, or systemd --user) runs the app's own program file. After an update the app restarts the service, with no prompt, as soon as nobody is connected through it, so that it runs the new version.

## Window, tray and background

Closing the window keeps RemoHop running in the tray (the menu bar on macOS), so incoming connections stay possible; Quit in the tray menu ends it and every connection. Starting RemoHop again brings the window back. Where the system has no tray (a Linux desktop without AppIndicator support), closing the window quits.

The window uses the system's web engine: WebView2 on Windows (part of Windows 10 and 11), WKWebView on macOS, WebKitGTK on Linux (the remote desktop there needs GStreamer's H.264 decoder, `gstreamer1.0-libav` on Debian and Ubuntu). Without one the app opens in a browser window instead, as does `remohop app` from the command-line binary.

On Linux `remohop-app` is linked against the GNU C library (it loads GTK for its window); on musl systems such as Alpine, run `remohop app` from the static `remohop` binary, which opens the app in a browser.

## Quick support

To help someone just once without anything staying behind, they download **Quick Support** instead (`RemoHop-QuickSupport.exe`, `RemoHop Quick Support.app`, `remohop-quick`): the same program, which starts in quick-support mode by its name, shares the screen at once and quits when its window closes. See [Quick support](quick-support.md). On macOS the system treats RemoHop and RemoHop Quick Support as two apps, so Screen Recording and Accessibility are granted to each separately (System Settings > Privacy & Security).

## Security

The window is a page served by the app on `127.0.0.1` with a random token in its address, the same protections as [quick support](quick-support.md), and nothing in it is reachable from another machine. The computers you connect to run in frames that only the app's own page may show. The design notes are in [desktop-app.md](../desktop-app.md).
