# Run your own server on a NAS (fnOS, Synology, QNAP, Unraid)

[中文](../zh/nas.md) · [Full self-hosting reference](self-hosting.md)

This page walks you through putting the RemoHop rendezvous server on a NAS at home and switching your computers and phones to it. You don't need to know Linux: most of it happens in the NAS's web interface.

## What you get

The rendezvous server does two jobs:

1. **Matchmaking:** it gives every computer an ID, helps the two sides find each other, and tries a direct connection (hole punching).
2. **Relay:** when no direct connection is possible, the screen goes through the server.

Your screen and files stay end-to-end encrypted. The server only sees ciphertext. Running your own server gets you:

- A nearby server: connections set up faster, and relayed sessions don't detour abroad.
- IDs that stay the same, because your own server assigns them, as long as you keep its data.
- No third-party server.

One thing to keep in mind: a relayed session uses your home connection's **upload** bandwidth. Most sessions connect directly and never use the relay.

## Step 0: check that you have a public IP (the important part)

Computers outside your home can only reach the NAS if your home connection has a public IPv4 address (or both sides have IPv6).

1. Log in to your router and find its **WAN IP**.
2. From your home network (not mobile data), open any "what is my IP" website.
3. Compare the two addresses:
   - **They match:** you have a public IP. Carry on.
   - **They differ**, or the WAN IP starts with `100.64`–`100.127`, `10.`, `172.16`–`172.31` or `192.168.`: you are behind your ISP's carrier-grade NAT, and nothing outside can connect in. Many ISPs give you a public IP if you ask. If yours won't, run the server on a small cloud VM instead (see [Self-hosting](self-hosting.md)).

Home IPs change every few days, so you also need **dynamic DNS (DDNS)**. It keeps a fixed name, such as `myhome.example.com`, pointing at your current IP. Most routers and NAS systems have a DDNS setting built in. Below, `myhome.example.com` stands for your name.

## Step 1: run the server on the NAS (Docker)

### fnOS

1. In the **App Center**, install **Docker**.
2. In Docker, open **Compose** and add a new project named `remohop` in a folder of your choice (menu names vary a little between versions).
3. Paste the following, choose to start it after creating, and confirm.

```yaml
services:
  signal:
    image: ghcr.io/readori/remohop-signal:v1.0.21   # see the releases page; pin a version
    container_name: remohop-signal
    restart: unless-stopped
    network_mode: host          # use the NAS's network directly: the most reliable for UDP
    command:
      - --relay                 # turn the relay on
      - --relay-ports=40000-40099
    volumes:
      - remohop-data:/data      # the server key and the ID table: never delete it, or every ID changes
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]

volumes:
  remohop-data:
```

4. Wait until the container is running and shows "healthy".

### Synology (Container Manager), QNAP (Container Station), Unraid

Same idea: create a project or stack (compose), paste the file above and start it. Without compose, fill in the same things by hand:

- the image;
- `host` network mode;
- the two arguments;
- a volume mounted at `/data`.

### Pulling the image is slow or fails

The image is on ghcr.io. Try these in order:

1. Set a registry mirror or proxy in the NAS's Docker settings, then pull again.
2. Use another computer with a good connection. Run the two commands below there, copy `remohop-signal.tar` to the NAS, and import it under **Images → Import**. If the NAS is ARM (`uname -m` prints `aarch64`), use `arm64` instead of `amd64`.

   ```bash
   docker pull --platform linux/amd64 ghcr.io/readori/remohop-signal:v1.0.21
   docker save -o remohop-signal.tar ghcr.io/readori/remohop-signal:v1.0.21
   ```

3. Skip Docker altogether: see [Without Docker](#without-docker-fnos-and-other-debian-based-systems).

### Already running a RustDesk server?

A RustDesk server also uses port 21116. Move RemoHop to another port:

1. Add `- --listen=:21216` under `command:`.
2. Add this above `read_only: true`:

```yaml
    environment:
      REMOHOP_HEALTH_ADDR: 127.0.0.1:21216
```

Below, read `21216` for `21116` and `21217` for `21117` (the detection port is always the main port plus one).

## Step 2: forward the ports on your router

In the router's port forwarding settings (sometimes called "virtual server"), forward these **UDP** ports to the NAS's LAN IP:

| External | Internal | Protocol | Purpose |
|---|---|---|---|
| 21116 | 21116 | UDP | matchmaking (required) |
| 21117 | 21117 | UDP | NAT type detection (recommended) |
| 40000–40099 | 40000–40099 | UDP | relay (recommended) |

Check these:

- Choose **UDP** (or UDP+TCP). TCP only is the most common mistake.
- If the NAS runs its own firewall, open the same UDP ports there.
- If your ISP's modem also routes, forward the ports there too, or switch the modem to bridge mode.

## Step 3: get the server's key (optional, recommended)

Open the logs of the `remohop-signal` container and find:

```
server key: XXXXXXXX...
```

That is the server's public key. Clients that pin it refuse a server pretending to be yours.

## Step 4: switch computers and phones to your server

**Desktop app:** open **Settings**, choose **My own server** and enter `myhome.example.com`. Add `:21216` only if you changed the port.

**Computers with unattended access on:** the unattended service uses the server it had when it was turned on or last updated. After you change the server, macOS and Linux move the service over by themselves. On Windows, Unattended access says it "still uses the previous rendezvous server": click **Update the service** and approve the administrator prompt. A server key pinned with `remohop config set signal-pin` (below) goes to the service too, and a changed key gets the same notice. Older versions of the app don't show this; there, turn **unattended access** off and on again.

**Phone app:** Settings → Server. Enter the same address.

**Command line (with the key pinned):**

```bash
remohop config set signal myhome.example.com
remohop config set signal-pin KEY_FROM_STEP_3
```

**Every computer gets a new ID once when you switch servers**, because the server assigns IDs. After that, IDs stay the same for as long as the server's data volume exists.

## Step 5: check it works

On any computer, run:

```bash
remohop doctor
```

It checks:

- that the server answers;
- that its key matches;
- what kind of network the computer is on.

Then connect to a home computer from **outside** (for example a laptop on a phone hotspot).

## Questions

**Clients cannot reach the server.**
Check:

1. that the container is running;
2. that the forwarded ports are UDP;
3. that the name resolves to your current public IP;
4. that you are not behind carrier-grade NAT (step 0).

Some routers cannot reach their own public address from inside (no NAT loopback). Always test from outside.

**The ID changed again.**
The data volume (`remohop-data`) was deleted or renamed. Upgrading the image and restarting the container keep IDs.

**How to upgrade.**
Change the version in the compose file and redeploy. The volume stays, and so do the IDs.

**Sessions are slow or often relayed.**
Run `remohop <ID> ping`. "relayed" means the session goes through your server and is limited by your upload bandwidth. Turning on UPnP on the router, or forwarding a port to the host computer, helps direct connections.

## Without Docker (fnOS and other Debian-based systems)

fnOS is based on Debian and has systemd, so it can run RemoHop directly:

1. From the releases page, download `remohop_linux_amd64.tar.gz` (`remohop_linux_arm64.tar.gz` for ARM). Upload it with the NAS's file manager.
2. Turn on SSH in the NAS settings, log in, go to the upload folder and run:

```bash
tar xzf remohop_linux_amd64.tar.gz
sudo install -m 755 remohop /usr/local/bin/remohop
sudo /usr/local/bin/remohop service install --role signal --relay --relay-ports 40000-40099
sudo remohop signal --show-key --data /var/lib/remohop-signal
```

The last command prints the server key. Continue with [step 2](#step-2-forward-the-ports-on-your-router).

The service starts at boot. To upgrade:

1. Replace `/usr/local/bin/remohop`.
2. Run `sudo systemctl restart remohop-signal`.
