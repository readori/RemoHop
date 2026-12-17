# RemoHop

English | [简体中文](README.zh-CN.md)

RemoHop is a peer-to-peer remote control tool. One static Go binary, `remohop`, is the command-line client, the host daemon on the machine you want to control, the rendezvous server that introduces the two machines, a browser gateway, and an MCP server that lets AI agents use remote machines. Sessions are end to end encrypted and go directly between the two machines by default.

## What it does

| Capability | Notes | Docs |
|---|---|---|
| Shell and background jobs | persistent interactive shells, single commands, jobs that keep running after you disconnect; PowerShell on Windows hosts | [Shell and jobs](docs/en/shell-and-jobs.md) |
| Files | list, copy, sync, deliver to the remote Downloads folder; large files resume; mount a remote directory locally | [Files](docs/en/files.md) |
| Port forwarding and Wake-on-LAN | TCP and UDP forwards, TCP reverse forwards, Wake-on-LAN | [Forwarding](docs/en/forwarding.md) |
| VPN | a virtual IPv4 link inside the session, to reach the host's networks or use the host as an exit | [VPN](docs/en/vpn.md) |
| Mesh network | the devices of your account (Linux, macOS, Windows) in one private network with names like `nas.remohop`; works next to Tailscale | [Mesh network and Tailscale](docs/en/mesh-and-tailscale.md) |
| Serial and USB | a remote serial port as a local virtual one; USB/IP (Linux) | [Serial and USB](docs/en/serial-and-usb.md) |
| Clipboard | two-way sync of text and images, with history | [Clipboard](docs/en/clipboard.md) |
| Remote desktop and GUI automation | view and control the screen in a browser (H.264 or AV1), with audio, multiple monitors and recording; screenshots, clicks, typing | [Screen and remote desktop](docs/en/remote-desktop.md) |
| Browser client | `remohop web` serves desktop, terminal, files, clipboard and system info in a browser | [Browser client](docs/en/web-gateway.md) |
| Quick support | the other person double-clicks one program, reads you an ID and a password, and presses Allow for every connection | [Quick support](docs/en/quick-support.md) |
| AI agents | MCP server (29 tools), six Agent Skills, scoped and expiring grants | [AI agents](docs/en/ai-agents.md) |
| Host access control | feature switches, approval, one-time passwords, key logins, audit log | [Host access control](docs/en/host-access-control.md) |
| Accounts (optional) | group your own devices and see which are online; grants no access | [Accounts](docs/en/accounts.md) |
| Same network, no server | `remohop lan` and the desktop app find the RemoHop computers on the local network (mDNS); connect by address, nothing to set up | [Quick start](docs/en/quick-start.md#find-hosts-on-this-network) |
| Your own server | run the rendezvous server yourself, optionally with a relay and a websocket bridge | [Self-hosting](docs/en/self-hosting.md) |
| Mobile | Android and iOS apps: controllers, and on Android the phone can also be viewed and controlled ([App Store](https://apps.apple.com/app/id6838609056), [Google Play](https://play.google.com/store/apps/details?id=com.remohop.app)) | [Mobile apps](docs/en/mobile-apps.md) |

Security: QUIC with TLS 1.3 inside, a password-authenticated key exchange (CPace) bound to the connection, host keys pinned on first use. A relay exists only if the rendezvous operator turns it on, is used only when no direct path can be made, and carries the same encrypted session. Accounts are optional and grant no access. There is no built-in default rendezvous server. RemoHop has not had an independent security audit. See [docs/security.md](docs/security.md).

## How RemoHop compares

How RemoHop differs from remote desktop tools (TeamViewer, AnyDesk, RustDesk, Chrome Remote Desktop) and from network tools (Tailscale, ZeroTier, NetBird, frp, ngrok), checked in December 2026 against each vendor's public pages. The full comparison, which also covers Parsec, Splashtop, RealVNC Connect, MeshCentral and Windows Remote Desktop, with sources and the places where RemoHop is still behind, is at [remohop.com/compare](https://remohop.com/compare/).

**RemoHop's advantages:**

- **Open source, and free at work**: AGPL-3.0; the open-source edition is free for any use, commercial use included, and nothing in it checks.
- **Your own server is one command, or none**: `remohop signal` is the whole rendezvous server; on a LAN, connect by address with no server.
- **Direct through NAT, end-to-end encrypted**: RemoHop punches through NAT itself, so you need no public IP, no open port and no VPN. QUIC with TLS 1.3 and CPace; a relay only as a last resort.
- **AI agents built in, under limits the host enforces**: an MCP server (29 tools) and Agent Skills; the host's grant limits commands, folders and time, and can require approval and recording.
- **Every job over one connection**: remote desktop, persistent shells and background jobs, files (copy, sync, mount), TCP and UDP port forwarding, a VPN, a mesh network, serial and USB, clipboard and remote printing.
- **Any device, any client**: hosts on Linux, macOS, Windows and Android; control from the desktop app, a browser, the iPhone and Android apps or the command line; Quick Support for people who never open a terminal.
- **Every feature is a command**: it fits in scripts, CI jobs and runbooks.
- **The host's owner stays in charge**: features switched off one by one, approval for every login, one-time passwords and an audit log.

**What you can do with it:**

| Job | Command (`dev` is a paired host) |
|---|---|
| Help family or a customer: they double-click Quick Support | `remohop 276941009 desktop` |
| Reach a home or office machine behind NAT, no public IP | `remohop dev desktop`, `remohop dev shell` |
| Let an AI agent work on a machine within limits | `remohop host grant ... --for 2h --cmd "go test" --approve first`, then `remohop mcp` |
| Open a service behind NAT (like `ssh -L` / `ssh -R`, TCP or UDP) | `remohop dev forward -b 18080:8080`, `remohop dev forward -R 9000:3000` |
| Copy, sync and mount files | `remohop dev cp`, `remohop dev sync`, `remohop dev mount` |
| Run a long job and come back later | `remohop dev spawn --name build make -j8`, `remohop dev logs -f build` |
| Put all your devices on one private network | `sudo remohop net up`, `ping nas.remohop` |
| Use a serial port on a remote board | `remohop dev serial -b ttyUSB0 115200 --local /tmp/board` |

**Compared with remote desktop tools:**

| | RemoHop | TeamViewer | AnyDesk | RustDesk | Chrome Remote Desktop |
|---|---|---|---|---|---|
| Source code | Open (AGPL-3.0, or a commercial license) | Closed | Closed | Open (AGPL-3.0) | Closed |
| Free for work use | Yes, any use, never checked | No: free for private use only | No: free for personal use only | Yes, the open-source edition | Yes |
| Run your own server | Yes, free: the same program (`remohop signal`) | The vendor's cloud | On-Premises, with the Ultimate license | Yes, free; the Pro server is paid | Google's infrastructure |

**Compared with network tools:** network tools connect machines, and you then run SSH, RDP or VNC over them. RemoHop makes the connection itself (hole punching, a relay only as a last resort) and carries the desktop, shell, files and forwards over it:

| | RemoHop | Tailscale | ZeroTier | NetBird | frp | ngrok |
|---|---|---|---|---|---|---|
| What it is | Remote control, with forwarding, a VPN and a mesh network | Mesh VPN (WireGuard) | Virtual network | Mesh VPN (WireGuard) | Reverse proxy | Hosted tunnels to the internet |
| Source code | Open (AGPL-3.0) | Client open (BSD-3-Clause); coordination server closed | Core open (MPL-2.0); network controller source-available | Open (BSD-3-Clause; servers AGPL-3.0) | Open (Apache-2.0) | Closed |
| Your own server | Yes, free | Headscale, a separate open-source project | Controller under a commercial source-available license | Yes, the free Community Edition | Yes, required (frps) | Hosted service |
| Free for work use | Yes | No: the free Personal plan is non-commercial | A free plan with limits | Yes, self-hosted | Yes | A free plan with limits |

Tailscale is the more complete mesh network (single sign-on, sharing, an admin console, Funnel); RemoHop works alongside it and uses a tailnet address as one more path. See [Mesh network and Tailscale](docs/en/mesh-and-tailscale.md).

- **AI agents with limits the host enforces**: a built-in MCP server (29 tools) and Agent Skills; the host enforces grants that limit commands, folders and time, and can require approval and recording.
- **More than a remote screen**: remote desktop, shells and background jobs, files (copy, sync, mount), TCP and UDP port forwarding, a VPN, a mesh network, serial and USB, clipboard and remote printing over one connection.
- **Direct and end-to-end encrypted**: QUIC with TLS 1.3 and CPace, straight between the two machines when possible; a relay only when needed and allowed.
- **One program, scriptable**: the client, the host and the server are the same `remohop` binary, and every feature is a command.

Where it is behind: it is a young project without an independent security audit yet, the Windows binaries are not code-signed yet, and as a network `remohop net` is small next to Tailscale.

## Platforms and status

- Linux is the reference platform. The repository's CI runs the Go tests (with the race detector) and the NAT lab (end-to-end runs across kernel NATs in network namespaces) on Linux.
- The main macOS and Windows features (remote desktop, input, mounts, VPN, Windows unattended access) are covered by end-to-end runs on hosted runners, but not checked by a person on physical desktops; the quick-support window and audio have not been run on those systems yet.
- Releases are on [GitHub Releases](https://github.com/readori/RemoHop/releases), with every download listed at [remohop.com/download](https://remohop.com/download/); see [Install](docs/en/install.md). Windows binaries are not code-signed yet.
- Details: [Platform support and limitations](docs/en/platforms.md).

## Quick start

```bash
make build                                 # writes bin/remohop; needs the Go version in go.mod
remohop signal                                 # on a public machine with open UDP ports: the rendezvous server
remohop config set signal sig.example.net      # once on the host and once on your machine
remohop host                                   # on the host: prints its ID and a temporary password
remohop 276941009 shell                        # on your machine: asks for the password, opens a remote shell
```

The full walkthrough (pairing, running the host as a service, direct connections without a rendezvous server) is in [Quick start](docs/en/quick-start.md) and [Install](docs/en/install.md).

## Documentation

The index of all documents is [docs/README.md](docs/README.md).

- Getting started: [Install](docs/en/install.md) · [Quick start](docs/en/quick-start.md) · [Quick support](docs/en/quick-support.md)
- Using RemoHop: [Shell and jobs](docs/en/shell-and-jobs.md) · [Files](docs/en/files.md) · [Forwarding](docs/en/forwarding.md) · [VPN](docs/en/vpn.md) · [Mesh network and Tailscale](docs/en/mesh-and-tailscale.md) · [Serial and USB](docs/en/serial-and-usb.md) · [Clipboard](docs/en/clipboard.md) · [Screen and remote desktop](docs/en/remote-desktop.md) · [Browser client](docs/en/web-gateway.md) · [Accounts](docs/en/accounts.md) · [AI agents](docs/en/ai-agents.md) · [Mobile apps](docs/en/mobile-apps.md)
- Hosts and servers: [Host access control](docs/en/host-access-control.md) · [Self-hosting](docs/en/self-hosting.md) · [How it works](docs/en/how-it-works.md)
- Reference: [Platform support and limitations](docs/en/platforms.md) · [Building and testing](docs/en/building.md)
- In-depth references (English): [Security model](docs/security.md) · [Troubleshooting](docs/troubleshooting.md) · [Grants and MCP client setup](docs/agents.md) · [Mesh network in detail](docs/net.md) · [Public server](docs/public-server.md) · [Architecture](docs/ARCHITECTURE.md) · [Roadmap](docs/ROADMAP.md) · [Agent Skills and MCP](skills/README.md)

## License

RemoHop is dual-licensed: [GNU AGPL-3.0](LICENSE) for everyone, and a commercial license from the copyright holder for uses the AGPL does not fit. The AGPL's network clause matters to operators: if you run a **modified** `remohop signal` or `remohop web` for other people, you must offer them your modified source. Running unmodified RemoHop adds no obligation. **Any work based on this code must name RemoHop and link to https://github.com/readori/RemoHop, and keep the [NOTICE](NOTICE) file**; a modified version may not present itself as the original or use the RemoHop name for its own product (additional terms under AGPL-3.0 section 7). Details, including third-party licenses and why ffmpeg is not bundled, are in [LICENSING.md](LICENSING.md); contributions need a CLA ([CONTRIBUTING.md](CONTRIBUTING.md)).

Contact: <info@remohop.com> (commercial licensing, the CLA, and security problems that should not be reported in public). For questions and chat there is also Telegram: [t.me/remohop](https://t.me/remohop).
