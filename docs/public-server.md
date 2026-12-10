# Running a public rendezvous server

This page is for operators who offer `remohop signal` to people they do not know, for example as the default server of a distribution of `remohop`. The rendezvous service itself is cheap and stays open to everyone. The relay is the part that costs bandwidth, so it has access controls and a budget.

## Recommended flags

For an Oracle Cloud Always Free micro VM (1/8 OCPU, 1 GB RAM, 10 TB of outbound traffic a month), with the websocket bridge behind a Cloudflare Tunnel:

```bash
sudo remohop service install --role signal --relay --relay-ports 40000-40099 -- \
    --relay-kbps 2000 --relay-per-source 2 --relay-monthly-gb 8000 \
    --relay-deny /etc/remohop/relay-deny \
    --ws-listen 127.0.0.1:8080 --ws-real-ip-header CF-Connecting-IP \
    --ws-url wss://relay.example.com/remohop/v1/udp
```

| Flag | What it does |
|---|---|
| `--relay-kbps 2000` | Per-session cap for anonymous sessions (2 Mbit/s). Traffic over the cap is paced, not cut off. |
| `--relay-per-source 2` | At most two relayed sessions at a time per address (an IPv6 address counts by its /64). Both peers count, and so does the real address of a websocket client. A session is freed as soon as the client closes it. |
| `--relay-monthly-gb 8000` | Monthly relay budget (UTC calendar month). At 80 % anonymous sessions get half their rate. At 100 % new anonymous sessions are refused. At 110 % all new sessions are refused. It is counted in `--data` and survives restarts. |
| `--relay-deny FILE` | No relay for the addresses, networks and identity keys listed. Listed keys also cannot register as hosts. |
| `--ws-listen` / `--ws-real-ip-header` | The websocket bridge for networks without UDP. See [Self-hosting](en/self-hosting.md#networks-that-allow-only-https-websocket-bridge). |
| `--ws-url` | Where the bridge is, announced to every machine that reaches the server over UDP, so that people do not have to configure it. Your users set only the server's address (the desktop app and Quick Support do), and a network without UDP is exactly where they cannot look anything up. Without it machines try `wss://SERVER-NAME/remohop/v1/udp` on port 443; if your bridge is not there (behind a Cloudflare Tunnel it has a hostname of its own), announce it. |

If you also run accounts (`--accounts`, with SMTP), sessions where either peer is a verified member of an account on your server can get a better tier:

```bash
    --accounts ... --relay-account-kbps 8000           # account devices get 8 Mbit/s
    --accounts ... --relay-for accounts                # relay only for account devices
```

A host proves its identity key when it registers. A client proves its key by signing its relay request, and the signature is bound to its TLS connection and to that introduction. The server checks membership in its own account ledger. An account that is only claimed counts for nothing. A client sends its key only if it is a member of an account on that very server (checked by the server's pinned key). Otherwise its relay requests are anonymous.

The rendezvous service (IDs, presence, introductions, hole punching) has its own per-address rate limits and is never restricted by these flags. Only the relay is.

## The deny list

One entry per line, `#` starts a comment:

```
# abuse report 2026-11-02
203.0.113.7
198.51.100.0/24
2001:db8:1234::/48
Xk3...base64-identity-key...=
```

The server re-reads the file within 10 seconds of a change, and at once on SIGHUP (`sudo systemctl kill -s HUP remohop-signal`). If the file has a syntax error, the previous list stays in force and the error is logged. Under the installed service, keep the file outside `/home` and `/tmp`; the sandbox hides those.

## Relay nodes

Every packet of a relayed session makes the detour through the relay. Two peers that are near each other but far from the server (both in Tokyo, say, with the server in Frankfurt) pay the round trip to the server on every packet. A relay node runs just the relay, on another machine, for one rendezvous server. Peers near it are relayed there instead. The server keeps every decision; the node only forwards the sessions the server hands it.

On the node, any machine with a public address:

```bash
sudo remohop service install --role signal --name remohop-relay --relay-ports 40000-40099 -- \
    --relay-node --upstream rendezvous.example.net --upstream-pin SERVER-KEY
sudo remohop signal --relay-node --show-key --data /var/lib/remohop-relay
```

`SERVER-KEY` is what `remohop signal --show-key` prints on the server; the node refuses any other server. Open UDP 21116 (the node's `--listen` port: its connection to the server, and the port peers measure their round trip against) and the relay range. `remohop signal --relay-node --print-firewall --relay-ports 40000-40099` prints the commands. The node takes `--listen`, `--data`, `--relay-ports`, `--relay-kbps`, `--relay-total-kbps` and `--relay-max` as the server's relay does. Its `--relay-kbps` is the most it gives any one session, whatever the server asks.

Peers are told the address the node connects to the server from. A node behind a 1:1 NAT (a cloud machine with a floating or elastic address, say) or with several addresses may connect from one that peers cannot or should not use. Give it `--public-addr 203.0.113.7`, or `203.0.113.7:21116` if its `--listen` port is reachable there under another number. Its relay ports keep their numbers on that address, so a NAT in front of it must forward them unchanged.

On the server, list the node's key in a file, one node per line, with a short name for the logs and, optionally, the address peers are to reach it at:

```
# relay nodes: KEY [NAME [ADDRESS]]
Xk3...base64-node-key...=  tokyo
Qm9...base64-node-key...=  sao-paulo  198.51.100.20
```

and add `--relay-nodes /etc/remohop/relay-nodes` to a server that runs `--relay`. The file is re-read like the deny list (within 10 seconds, and on SIGHUP). A node taken off the list is disconnected at once, and its sessions end.

Where peers reach a node, in this order:

1. The address on its line in the file (an IP address, or IP:PORT for its `--listen` port; without a port, the port the node names or connects from). The server takes it as it is. Changing it disconnects the node, which connects again under the new one.
2. The address the node names with `--public-addr`. The server considers it only from a node whose key is listed, and uses it only if a probe it sends there from one of its relay ports is answered by a RemoHop reflect responder within 1.5 seconds. Otherwise it logs a warning and uses 3. The node logs a warning when the server tells peers another address than its `--public-addr`.
3. The address the node's connection to the server comes from.

The trade-off: an address in the file is the operator's word, needs nothing from the node, and cannot be changed by whoever runs the node or holds its key. `--public-addr` is set where the node runs, which is convenient when someone else runs it or its address changes, but the server then trusts the node's word, checked only by the probe. The probe keeps a listed node from pointing peers' probes and relayed packets at a machine that is not a RemoHop server or node; it does not prove that the machine answering is that node, so a node could still send its peers to another RemoHop relay. Relayed traffic is then capped by the session's rate as always. Pin the address in the file for a node run by someone you trust less than yourself. A node with a key that is not listed is refused, and the refusal is logged with its key, so you can copy it from the log as well. `--relay-nodes-only` makes the server relay through its nodes only and open no relay ports itself; peers too old to know about nodes, and peers on the websocket bridge, then get no relay at all.

How a session goes to a node:

- The server sends the addresses of its connected nodes (at most 8, see below) to hosts when they register and when a client asks for them, and to clients when they ask for a host. Each peer measures its round trip to each node with the same small UDP probe it uses for NAT detection, from a separate socket so that its NAT mappings for punching are not disturbed. A host measures when it registers and every 10 minutes; a client measures while its request is in flight. Peers report what they measured with their relay requests.
- With more than 8 nodes up, each peer is told of its own 8. A peer cannot usefully measure dozens of nodes every time, and the server does not know where the peer is, but it knows its own round trip to each node and to the peer. By the triangle inequality, a peer's round trip to a node is at least the difference of those two, so a node whose difference is large is surely far from the peer, while one whose difference is small may be near; this bound never calls a near node far. The server therefore lists, in this order: up to 3 nodes the peer itself reported nearest last time; for a client, up to 2 the host it asks for reported nearest, so that both peers measure the nodes where they could meet; then nodes by that bound (and, where it is equal, by the sum of the two round trips) up to 6; and 2 that go round all the other nodes, changing every 10 minutes and differing between peers, so that a host that stays connected measures every node in time and a node the estimate misjudges still gets its chance. Round trips over the internet do not always obey the triangle inequality, so this is an estimate; it only decides what peers measure, and the choice is still made on what they measured. A session goes only to a node listed to both peers.
- The server decides whether to relay exactly as for its own relay: the per-address limit, the deny list, the tiers and the monthly budget all apply, and are counted in the same places. Then it picks the relay with the smallest sum of the two peers' round trips. Its own relay counts with the round trips it measures on the peers' connections to it, and wins unless a node is more than 5 ms nearer. Missing measurements make a node less likely, never more: a node that only one peer measured, or neither, comes after the server's own relay, and a node a peer could not reach comes last. A node a peer was not told of, or was told of too recently to have measured it, counts as not measured by that peer, not as unreachable.
- The server gives the node the session's key and its rate, and the node opens a port for it. A node that does not answer within 2 seconds, or is full, is skipped and the next one tried (the server's own relay included).
- The node reports the bytes of each session every 5 seconds and when it ends. The server adds them to the monthly budget, the hourly summary and the panel, and frees the per-address slots when the session ends. What a node may report is capped by the session's rate, so a faulty node cannot run the budget out faster than its sessions could.
- Peers bind to the node's port with the same authenticated packets as to the server's relay. A peer binds only to the server's address or to a node the server listed to it, so neither a peer nor anyone else can make another peer relay somewhere else.
- Peers that predate relay nodes, and the websocket bridge, use the server's own relay as before. A peer of this version with an older server does too.
- A node's sessions survive a short loss of its connection to the server. The node keeps relaying them for 60 seconds while it reconnects, and the server keeps them on its books (their per-address slots stay taken) for as long. Once the node is back, it reports the sessions it still serves with their byte counts; the server takes back those it holds for a node with the same key, counts the bytes since the last report once, and the node ends any the server does not take back. Whatever is not taken back within 60 seconds ends on both sides, and so does everything when the server itself restarted, since it then knows none of them. A node taken off the list loses its sessions at once. With a node or a server from before this, sessions end with the connection, as they did; the peers then repair the session as for any path that dies.

Costs: setting up a session through a node takes one more round trip between the server and the node, and a client may wait up to 300 ms for its measurements. The address a node is offered under (see above) has to be reachable from the peers and not shared with other machines, and the same goes for the node's relay ports.

The hourly `relay summary` counts nodes connected and sessions on nodes. The panel's Relay page has a table of the nodes: for each, its name from the list, the address peers are told (or the pinned one while it is down), how long it has been up, its sessions now out of its maximum and those held while it reconnects, the bytes it relayed this month, and how many sessions it got because both peers measured it as the nearest, with when it last got one. The bytes and choices are kept in memory: they start at zero when the server starts. The table shows your nodes' addresses but never a peer's. The log has `relay node up` and `relay node down` with the node's name and address, and each relay session line names the node it went to.

## Watching it

- `sudo remohop signal --status --data /var/lib/remohop-signal --relay-monthly-gb 8000` prints this month's relayed bytes and the budget state. The running server writes the count about once a minute.
- The startup line shows the limits in force and this month's usage so far.
- Once an hour the log has a `relay summary` line: sessions started, bytes relayed, active sessions, and refusals by reason (`per_source`, `mode`, `deny`, `budget`, `full`). It contains no addresses.
- Lines at 50 %, 80 %, 100 % and 110 % of the budget are logged once per month.
- `--panel 127.0.0.1:8810` (or `remohop service install --role signal ... --panel 127.0.0.1:8810`) serves a read-only web panel with the same counts and their trends over 24 hours and 7 days, the limits and how close the server is to each, and recent warnings. Like the summary it shows no addresses, IDs, emails or keys, except the names and addresses of your own relay nodes. Reach it over an SSH tunnel or a Cloudflare Tunnel with Access: see [The operator's web panel](en/self-hosting.md#the-operators-web-panel).
- `journalctl -u remohop-signal` shows everything else.

## What a public operator can and cannot see

The server never sees session content. Sessions are end-to-end encrypted and authenticated between the two machines, and a relay passes ciphertext. The server cannot learn passwords or join a session. It does see metadata:

- **Rendezvous:** each host's identity key, its 9-digit ID, its public address while it is online, and when it was last seen. For each introduction it sees which address asked for which ID.
- **Relay:** both peers' addresses, start time, duration and byte count of each relayed session. A client's identity key appears only if it is an account member asking for its tier.
- **Websocket bridge:** the client's address (from Cloudflare's header), when it connected and how many bytes it carried.
- **Accounts:** the hash of each email address, the devices' identity keys and names, and the signed membership log. Login codes are mailed and never stored.
- **Relay nodes:** the server learns each peer's round trip to each node (a few numbers per relay request, not logged). A node's operator, if that is someone else, sees what the server's relay would see for the sessions it carries: both peers' addresses, timing, sizes and byte count of ciphertext. A node is not told IDs, identity keys or accounts, keeps nothing on disk but its own key, and every peer may send it the same round-trip probe the server answers. Name the nodes and who runs them in your notice.

Memory: what the server keeps per introduction (for a relay request that may follow) is a few dozen bytes and is dropped after a minute, so a 1 GB VM is ample. Keep UDP 21117 open next to 21116: peers measure their NAT against it.

Two machines registering with the same identity key (a cloned VM image, a copied configuration directory) would replace each other once a second. The server notices the ping-pong, keeps one online, refuses the other for ten minutes with a message that says why, and logs a warning naming both addresses.

What the server writes to its log by default: hosts going online and offline (ID and address), hosts that moved to another address (asked to register again), relay sessions starting and ending (both addresses, tier, rate, duration, bytes), websocket connections opening and closing (address, duration, bytes), account logins, and the hourly summary. With `-v` it also logs each introduction. The logs go to the systemd journal. Set a retention period you can defend, for example `MaxRetentionSec=14day` in `/etc/systemd/journald.conf`, and say what it is in your notice.

## Privacy notice template

Adapt this to your setup and your jurisdiction. Keep it factual.

> **Privacy notice for the RemoHop rendezvous server at `<HOST>`**
>
> This server helps RemoHop devices find each other. When a direct connection is impossible, it can also relay the encrypted connection between them. It is operated by `<OPERATOR, CONTACT>`.
>
> **What we cannot see.** Connections between your devices are end-to-end encrypted. This server cannot read or change what you send, see your screen or files, or learn your passwords, and that includes relayed connections.
>
> **What the server processes.**
> - For devices that register as hosts: the device's public identity key, its 9-digit ID, its IP address while it is online, and when it was last seen.
> - For connection requests: which IP address asked for which ID.
> - For relayed connections: the IP addresses of both devices, start time, duration and amount of data.
> - If the server uses relay nodes: a relayed connection may pass through one of them instead (`<LOCATIONS, OPERATORS>`), which sees the same for that connection. Your device measures its round trip to them and tells the server.
> - For connections through the websocket endpoint: your IP address as reported by Cloudflare, connection times and amount of data.
> - If you create an account: a hash of your email address, your devices' public keys and names, and the account's signed device list. Your email address is used to send login codes through `<MAIL PROVIDER>`.
>
> **Logs.** The server logs devices coming online and going offline, relayed connections and websocket connections, with the IP addresses and data volumes listed above. Logs are kept for `<N>` days and then deleted. Hourly statistics contain no IP addresses.
>
> **Why.** To provide the service, to keep it within its limits (per-address and monthly caps), and to stop abuse.
>
> **Sharing.** We do not sell or share this data, except `<e.g. with Cloudflare, which carries the websocket endpoint, and Oracle Cloud, which hosts the server>` and where the law requires it.
>
> **Your choices.** You can run your own server (`remohop signal`) and point your devices at it. You can turn relaying off on your device (`remohop config relay off`). To delete an account, run `remohop account delete --yes`. An ID that is not used for 90 days is released.
>
> **Contact.** `<EMAIL>` for questions, deletion requests and abuse reports.
