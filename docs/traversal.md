# Hard networks: what connects, over what, and how fast

RemoHop connects two machines directly when it can and through the rendezvous server's relay when it cannot. This page lists the network classes where that is hardest, what a first connection ends up on in each, and how long it takes. The numbers come from the NAT lab, which anyone can run. Classes that do not connect are listed as plainly as those that do.

[how-it-works.md](en/how-it-works.md) explains the mechanisms; [troubleshooting.md](troubleshooting.md) is for a connection that fails on your own network.

## How it is measured

```bash
sudo test/natlab/natlab.sh hard                     # every class, 3 dials each
sudo NATLAB_RUNS=5 NATLAB_HARD=nat,proxy test/natlab/natlab.sh hard
```

The lab runs the real `remohop` binary in Linux network namespaces: a host and a client, each behind its own kernel NAT router and its own provider router, and a rendezvous server on the "Internet" between them. For this mode a small middlebox (`test/natlab/labproxy`) plays what an enterprise network puts in the way: an HTTP CONNECT proxy that tunnels only to port 443 and can ask for Basic, NTLM (NTLMv2, verified) or Negotiate authentication, a TLS-inspecting proxy with its own CA, and a captive portal.

- A **dial** is `remohop ID ping -c 1` with a password, from a client that remembers nothing of earlier dials (the relay and UDP-blocked hints are removed first). The **time** is the whole command, from its start to its end: rendezvous, the path, the login and one round trip. The lab's links have no latency, so times are what RemoHop itself adds: waits and timeouts. Add your round trips to them.
- A **rebinding** row is a 12-second shell session that prints a line every 100 ms while a NAT is given a new public address 3 seconds in. It says whether all 120 lines arrived and how long the longest silence was.
- Sections: `nat`, `loss`, `udp`, `proxy`, `tls`, `captive`, `rebind` (`NATLAB_HARD`, comma-separated). `NATLAB_MATRIX=FILE` keeps the table as tab-separated values.
- The mode runs in CI with the rest of the lab. A class that is known not to connect is printed as `gap` and does not fail the run; a class that connects must keep connecting, on the expected path.

## The matrix

Five dials per class; median time. "Relay" means the server was started with `--relay`; nothing is relayed on a server without it.

### NAT combinations

| Class | In the real world | First dial | Time |
|---|---|---|---|
| cone ↔ cone | two home routers | punched, 5/5 | 40 ms |
| cone ↔ cone, the host's NAT four hops out | a host in an office network (the firewall sits behind switches and core routers) or behind a carrier-grade NAT deep in a provider's network | punched, 5/5 | 360 ms |
| the same, relay | | punched, 5/5 | 360 ms |
| carrier-grade NAT on both sides | each side behind a home router and its provider's NAT | punched, 5/5 | 35 ms |
| cone host ↔ symmetric client (random ports) | a client on a mobile network or behind an enterprise firewall | **none**, 0/5 | fails after 4030 ms |
| the same, relay | | relayed, 5/5 | 1535 ms |
| symmetric host ↔ cone client | the reverse | **none**, 0/5 | fails after 4030 ms |
| the same, relay | | relayed, 5/5 | 1540 ms |
| symmetric ↔ symmetric | both sides on mobile networks or enterprise firewalls | **none**, 0/5 | fails after 1235 ms |
| the same, relay | | relayed, 5/5 | 40 ms |
| cone ↔ cone, 20 % packet loss | a bad Wi-Fi or mobile link | punched, 5/5 | 1030 ms |

A host opens its own NAT for the client with probes that are not meant to reach the client's NAT (low TTLs, see `internal/nat`). A NAT four or more hops from the host is out of reach of the first of them; the TTL is raised every 200 ms until the host hears from the client, which is where the 360 ms come from. A home router is opened at once.

The lab's symmetric NAT hands out ports at random. One that hands them out in sequence is punched by port prediction (see [how-it-works.md](en/how-it-works.md)), facing a cone NAT or another symmetric NAT that hands out its ports in sequence; the kernel has no such NAT (Linux keeps the source port where it can and picks a random one where it cannot), so those cases are covered by the tests on the simulated network instead (`internal/nat`: `TestPunchMatrix`, `TestPunchJoint`; `internal/dial`: `TestEndToEndJoint`).

### No UDP, proxies, inspection

In all of these the client's network lets no UDP out (DNS aside), so the session runs through the server's websocket bridge and relay, both of which the server's operator must have switched on.

| Class | In the real world | First dial | Time |
|---|---|---|---|
| UDP blocked, TCP 443 out, bridge configured (`signal-ws`) | a guest or office network that allows web traffic only | relayed over the bridge, 5/5 | 1040 ms |
| UDP blocked, TCP 443 out, server set by name only | the same network, a machine set up as the desktop app does it: `signal` is set, `signal-ws` is not. The bridge is found at the server's name, port 443 | relayed over the bridge, 5/5 | 1040 ms |
| UDP blocked later, server set by address, bridge announced (`--ws-url`) | a laptop that was online elsewhere before and learned from the server where its bridge is | relayed over the bridge, 5/5 | 1040 ms |
| the host's network without UDP (server set by name only), client on UDP | a host inside an office network | relayed, 5/5 | 35 ms |
| HTTP proxy (`HTTPS_PROXY`), no authentication | an office network where only the proxy reaches the Internet | relayed over the bridge, 5/5 | 1035 ms |
| HTTP proxy, Basic authentication | | relayed over the bridge, 5/5 | 1035 ms |
| HTTP proxy, NTLM authentication | a Windows-centred office network; user and password given in the proxy URL | relayed over the bridge, 5/5 | 1035 ms |
| HTTP proxy, Negotiate authentication (NTLM inside) | the same; the proxy offers Negotiate and takes NTLM in it, as for a machine without a Kerberos ticket | relayed over the bridge, 5/5 | 1035 ms |
| HTTP proxy, Negotiate authentication (Kerberos only) | a proxy that accepts only Kerberos tickets | **none**, 0/5 (RemoHop has no Kerberos; the error and `remohop doctor` say so) | fails after 4030 ms |
| TLS-inspecting proxy, its CA trusted by the machine | a managed machine in a network that decrypts HTTPS | relayed over the bridge, 5/5 | 1040 ms |
| TLS-inspecting proxy, its CA not trusted | an unmanaged machine in such a network | **none**, 0/5 (by design: the bridge's TLS is not to be trusted to a stranger; the session inside would still be end-to-end encrypted, but RemoHop does not weaken the check) | fails after 4040 ms |
| TLS inspection that refuses WebSocket | an inspection that lets only plain HTTP requests through | **none**, 0/5 | fails after 4050 ms |
| captive portal | hotel or airport Wi-Fi before signing in | **none**, 0/5 (nothing can connect until you sign in) | fails after 4040 ms |

The second in every row that connects is how long UDP is given once the bridge has shown that the server is there: the bridge is connected alongside after 0.3 s of silence, and UDP has until one second after the start (more on a slow network, and all of its four seconds where the server has answered anything over UDP: that network is slow or loses packets, it does not block UDP). The dials after the first remember that UDP is blocked (for five minutes per network) and take a fraction of that. The rows that fail still take four seconds, the whole time UDP is given when no bridge answers.

### A path that changes under a running session

| Class | In the real world | Session | Longest silence |
|---|---|---|---|
| the client's NAT takes a new public address, punched session | a router that reconnects to its provider, a mobile network that reassigns the address | survives, 120 of 120 lines | 3.1 s |
| the host's NAT takes a new public address, punched session | the same on the host's side | survives | 7.1 s |
| the client's NAT takes a new public address, relayed session | | survives (binds to its relay again) | 3.3 s |
| the host's NAT takes a new public address, relayed session | | survives (both get a new relay session) | 9 to 11 s |
| the direct path is cut for good, relay | a firewall starts to block UDP between the two networks | survives, on the relay | 5.1 s |

The client notices that the session has gone silent, or that nothing it sends is acknowledged, checks with a ping, and repairs the path with a fresh introduction ([how-it-works.md](en/how-it-works.md#when-the-path-dies-under-a-session)). About 3 seconds of every figure are the noticing: 2.5 s without a packet, then the ping. When the host's NAT changed, the host has to notice first, through its own connection to the rendezvous server (a keep-alive every 10 s), and register again. Without a relay the last row has no way out, and the session ends at its idle timeout.

A change of the machine's own address (Wi-Fi to mobile data, a new DHCP lease) is a different case: QUIC follows it by itself when the other side's NAT lets the new address in, and the repair above covers it when it does not.

### Far apart, on a path that loses packets

The lab's links have no latency and lose nothing. For two machines on different continents there is the timing test, which runs the same dial and host code over a virtual network that delays every packet by the distances given and loses a share of them at random:

```bash
REMOHOP_BENCH_REPORT=1 REMOHOP_BENCH_RUNS=6 REMOHOP_BENCH_LOSS=0.05 \
  REMOHOP_BENCH_CS=150ms REMOHOP_BENCH_HS=150ms REMOHOP_BENCH_CH=150ms \
  go test ./internal/dial -run TestConnectTiming -v -timeout 60m
```

The distances are one way: client to server (`CS`), host to server (`HS`), client to host (`CH`). A dial is everything from the start to the answer to a first command, for nineteen pairs of networks. The table has the median of one pair for each kind of path, and how many of all dials connected. On the rows with loss, six dials of a pair say little, because one lost packet costs about a second: there the punched pair was dialled forty times, and the figures of the relayed pairs move by half a second from one run to the next.

| One way: client–server / host–server / client–host | Packets lost | Punched | Relayed by the server | Relayed by a node near both | Connected |
|---|---|---|---|---|---|
| 20 / 30 / 25 ms | none | 0.41 s | 0.83 s | 0.53 s | all |
| 100 / 15 / 100 ms: the client abroad, the host near the server | none | 1.45 s | 1.86 s | 0.95 s | 57 of 57 |
| | one in ten | 2.06 s | 4.19 s | 1.57 s | 114 of 114 |
| 150 / 150 / 150 ms: all three far from each other | none | 2.42 s | 4.83 s | 1.79 s | 57 of 57 |
| | one in twenty | 3.09 s | 6.91 s | 2.16 s | 114 of 114 |

- **What distance costs.** A punched connection takes eight round trips: one to the server, two for the introduction (it travels to the host and back), one for the punch and the handshake between the machines, two for the login and two for the first command. The handshake travels with the first probe where neither NAT is symmetric, as in the pair of the table; behind a symmetric NAT it follows the punch, a ninth round trip. Nothing in the 2.4 s of the last rows is waiting. Through the relay every round trip between the machines goes by way of it, so a server far from both is the slowest case. The node of the last column is 5 ms from each machine: it shows what a relay costs when it is not out of the way, and what `--relay-nodes` (below) saves where the server is far and a node is not.
- **What loss costs.** A lost packet is sent again after about three round trips, which on such a path is close to a second each time. With one packet in twenty lost at 150 ms, half of all dials were done within 3.9 s, nine in ten within 8.0 s, and the slowest took 11.1 s.
- **What keeps a dial from failing there.** The host's wait for a login counts in round trips where a round trip is long (a client 600 ms away, through a relay, used to be hung up on when its login was lost once). When a login is lost so often that the host hangs up all the same (one relayed dial of 114 in an earlier run of the last row), the dialer logs in again over the path it has, twice at most, instead of failing. The NAT measurement asks seven times in its first second, because port prediction and hard-NAT punching need its answer. A handshake with the server that is slow is not taken for a network without UDP once the server has answered anything over UDP.
- **A host on the bridge looks again.** A host that registered through the websocket bridge, because UDP did not get through at that moment, tries the server over UDP beside the registration it has: after 30 seconds, then at growing intervals up to ten minutes. When that works and nobody is connected through the bridge, it registers over UDP, without going offline in between, and clients connect directly again.
- **Not measured.** The Internet loses packets in bursts and its latency moves; this network does neither. How the picture holds up once a session runs on such a path is a separate measurement (`TestWeakNetReportXvfb` in `internal/svc/desktop`).

### Not in the lab

- **IPv6-only networks with NAT64/DNS64.** The lab's kernel NATs are IPv4. The translation is covered by unit tests (`internal/nat/nat64_test.go`, `internal/dial/nat64_test.go`) with a simulated NAT64; it has been used on real networks only on iOS.
- **Symmetric NATs with sequential ports**, see above.
- **Latency and loss.** The lab's links add none; the timing test of the section above does.

## Compared with Tailscale

Tailscale is the yardstick for reaching machines in hard networks. The mechanisms side by side, as of this page:

| | Tailscale | RemoHop |
|---|---|---|
| Fallback when no direct path exists | DERP relays over HTTPS on port 443, always available, run by Tailscale | the rendezvous server's relay, only where its operator enabled it, with a per-session cap and a monthly budget |
| Without UDP | DERP is TCP | websocket bridge to the same relay, where the operator enabled it; found at the server's name or announced by the server, no configuration on the machines |
| HTTP proxy | environment and system settings, PAC on some systems; Basic, and on Windows the logged-on user's NTLM/Negotiate | environment, the `proxy` setting, and the system's settings on Windows and macOS (a PAC script is reported, not evaluated); Basic, NTLMv2 and Negotiate-with-NTLM with a user name and password. No single sign-on as the logged-on user, no Kerberos |
| Time to the first byte when UDP is blocked | DERP is connected from the start | about 1 s on the first dial in a network, then remembered |
| Hard NAT ↔ easy NAT | probing many ports at once (the "birthday paradox" of its NAT traversal write-up), else DERP | port prediction for sequential allocators, else the relay |
| Router port mapping | UPnP, NAT-PMP, PCP | UPnP, NAT-PMP, PCP |
| IPv6 | yes | one global address per peer; NAT64 on IPv6-only networks |
| From relay to direct | continuous, both directions | the client retries in the background and moves the session |
| A path that dies under a session | falls back to DERP at once, finds a new path | noticed after about 3 s; repaired by a fresh introduction and punch, or moved onto the relay where there is one (3 to 7 s of silence, about 10 s when a relayed host's NAT changed) |
| Diagnosis | `tailscale netcheck` | `remohop doctor` |

## For whoever runs the rendezvous server

Everything in the second table needs two things switched on at the server, both off by default ([self-hosting.md](en/self-hosting.md), [public-server.md](public-server.md)):

- `--relay` (with `--relay-ports`): the relay. Without it, the classes marked "relay" above do not connect, and neither does anything through the bridge.
- `--relay-nodes FILE` (optional): relay nodes elsewhere, so that peers far from the server are relayed near them. A relayed pair near a node took 530 ms instead of 830 ms for a whole command in the timing test (connect, login, one command; one way 20 to 30 ms to the server, 5 ms to the node), and 1.8 s instead of 4.8 s with the server 150 ms from both machines. Each round trip of the session is that much shorter. See [public-server.md](public-server.md#relay-nodes).
- `--ws-listen` (behind a TLS-terminating tunnel, or with `--ws-tls-cert`/`--ws-tls-key`): the websocket bridge, on TCP 443. Without it, a network without UDP cannot reach the server at all.
- The bridge has to be where machines look for it, since most are set up with the server's address only: at `wss://SERVER-NAME/remohop/v1/udp` on port 443, or announced with `--ws-url URL`. Behind a Cloudflare Tunnel the bridge has a hostname of its own, so it needs `--ws-url`; and a machine that has never reached the server over UDP only finds a bridge that is at the server's own name.
