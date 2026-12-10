#!/usr/bin/env bash
# End-to-end test of the real remohop binary through real Linux-kernel NATs.
#
# The host and the client each sit in their own network namespace behind
# their own NAT router. Each NAT has a provider router between it and the
# "internet" segment where the rendezvous server lives, so the two NATs are
# three hops apart, as real ones are:
#
#   sd-cli  192.168.2.2 -- sd-natB 100.65.2.2 -- sd-ispB 100.64.0.3 --+-- sd-inet 100.64.0.1
#   sd-host 192.168.1.2 -- sd-natA 100.65.1.2 -- sd-ispA 100.64.0.2 --+   (remohop signal)
#
# Neither LAN can reach the other, so a session only works if hole punching
# does. Needs root, iproute2 and iptables. It touches nothing outside the
# sd-* namespaces and removes them on exit; after every mode it checks that
# the root namespace (interfaces, routes, rules, firewall, forwarding,
# systemd-resolved's DNS settings, /etc/hosts, /etc/resolv.conf) is exactly
# as it was, since a process inside a namespace can still reach host-global
# state through shared files and the system bus (see root_snapshot).
#
# Usage: sudo test/natlab/natlab.sh [cone|symmetric|permissive|relay|relaynode|wsrelay|vpn|mesh|tailnet|samelan|mtu|rebind|routeloss|hard|all]
#
#   cone        home-router NATs: MASQUERADE, unsolicited WAN input dropped.
#               Every feature must work over a punched path.
#   symmetric   a random source port per destination on both sides. Punching
#               cannot work; remohop must fail fast with the symmetric-NAT
#               diagnostic.
#   permissive  like cone, but the routers accept unsolicited WAN input, so a
#               probe that arrives early leaves a conntrack entry that makes
#               the router rewrite the source port of the reply. The host's
#               low-TTL priming probes are what gets through this.
#   vpn         a tunnel to a machine on the host's LAN and the host as internet exit;
#               routes, firewall rules and sysctls must be identical after it ends,
#               also after SIGKILL of either side (iptables and nft hosts). Not in all.
#   relay       symmetric NATs again, with `remohop signal --relay`: the session
#               must come up over the relay and say so, and a client that
#               turned relays off must still refuse.
#   relaynode   symmetric NATs, a rendezvous server with --relay-nodes and a
#               relay node of it on the internet segment. With tc netem the
#               server's own packets are delayed by 40 ms, so the node is far
#               nearer to both peers: a session must be relayed through the
#               node, carry data, move the server's usage counters, and move
#               to the server's own relay when the node is killed under it.
#               Without netem the server relays through two nodes only
#               (--relay-nodes-only), and a session must move from the node
#               that is killed to the other one.
#   wsrelay     the client's network drops all UDP but DNS and lets TCP out
#               only to the server's websocket bridge (`remohop signal
#               --ws-listen`), then only to an HTTP CONNECT proxy: remohop must
#               fall back to the bridge by itself and connect through the
#               relay. Then the host's UDP is blocked too (both on the
#               bridge), then only the host's (client on UDP).
#   mesh        `remohop net`: three devices of one account behind three NATs form
#               a mesh, reach each other by name, a signed policy blocks a port,
#               one device is subnet router and exit node; everything is gone
#               after `remohop net down`.
#   tailnet     a fake Tailscale (an interface named tailscale0 with 100.x
#               addresses joining host and client, and a stub status file):
#               the tailnet candidate must win over a faster punched path.
#   samelan     host and client behind one router: the LAN path; then with
#               client isolation (bridge ports isolated, no hairpin) and the
#               relay on, a relayed session within a few seconds, not 12.
#   mtu         the client's uplink carries no IPv4 packet over 1300 bytes,
#               first silently (no ICMP), then with a 1300-byte link MTU on
#               the client's LAN: rendezvous, session and a 3 MB copy work.
#   rebind      the host's router gets a new public address under a
#               registered host: the host must register again by itself and
#               be reachable over a punched path at the new address.
#   routeloss   the client's default route disappears for a second during a
#               shell session (Wi-Fi roam, DHCP, VPN): the session survives.
#   hard        the hard network classes, one after the other, as a matrix of
#               what a first dial ends up on and how long it takes: mixed
#               and double (carrier-grade) NATs, packet loss, UDP blocked,
#               only TCP 443, an HTTP proxy without and with Basic, NTLM,
#               Negotiate and Kerberos authentication, a TLS-inspecting
#               proxy, a captive portal, and a NAT that takes a new address
#               under a running session. NATLAB_RUNS dials per class
#               (default 3); NATLAB_HARD=nat,loss,udp,proxy,tls,captive,rebind
#               picks sections; NATLAB_MATRIX=FILE keeps the table. Classes
#               that are known not to connect are listed as gaps (dialled
#               once unless NATLAB_RUNS is set) and do not fail the run;
#               see docs/traversal.md.
set -euo pipefail

MODE=${1:-all}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
LAB=$(mktemp -d /tmp/remohop-natlab.XXXXXX)
REMOHOP=$LAB/remohop
NS=(sd-inet sd-ispA sd-ispB sd-natA sd-natB sd-host sd-cli sd-lan sd-ispC sd-natC sd-c3 sd-nodeA sd-nodeB)
SIGNAL=100.64.0.1:21116
WSURL=ws://100.64.0.1:8080/remohop/v1/udp
PASSWORD=natlab-pass
FAILED=0

say()  { printf '\n== %s\n' "$*"; }
ok()   { printf '   ok    %s\n' "$*"; }
# NATLAB_STOP=1 ends the run at the first failure (with NATLAB_KEEP=1 the
# logs are then those of the failing step).
fail() { printf '   FAIL  %s\n' "$*"; FAILED=1; [ -z "${NATLAB_STOP:-}" ] || exit 1; }

# Deleting a namespace does not end the processes inside it, so stop them
# first: the daemons, the test web server, anything a failed check left.
stop_all() {
	local n pids
	for n in "${NS[@]}"; do
		pids=$(ip netns pids "$n" 2>/dev/null || true)
		[ -z "$pids" ] || kill $pids 2>/dev/null || true
	done
	sleep 0.3
	for n in "${NS[@]}"; do
		pids=$(ip netns pids "$n" 2>/dev/null || true)
		[ -z "$pids" ] || kill -9 $pids 2>/dev/null || true
	done
}

teardown() {
	stop_all
	local n l
	for n in "${NS[@]}"; do
		ip netns del "$n" 2>/dev/null || true
		# resolv.conf and hosts files the mesh test gives its namespaces
		rm -f "/etc/netns/$n/resolv.conf" "/etc/netns/$n/hosts"; rmdir "/etc/netns/$n" 2>/dev/null || true
	done
	rmdir /etc/netns 2>/dev/null || true
	# A veth end that link() or test_tailnet created in the root namespace
	# and an interrupted run did not move yet. Only these exact names.
	for l in $(ip -o link show | awk -F': ' '{print $2}' | sed 's/@.*//' | grep -E '^[xy]-(sd-[A-Za-z0-9]+-[a-z0-9]+|ts)$' || true); do
		ip link del "$l" 2>/dev/null || true
	done
}
cleanup() { teardown; if [ -n "${NATLAB_KEEP:-}" ]; then echo "natlab: kept $LAB"; else rm -rf "$LAB"; fi; }
trap cleanup EXIT

[ "$(id -u)" = 0 ] || { echo "natlab: must run as root" >&2; exit 2; }
for tool in ip iptables go; do
	command -v "$tool" >/dev/null || { echo "natlab: $tool not found" >&2; exit 2; }
done

(cd "$ROOT" && CGO_ENABLED=0 go build -o "$REMOHOP" ./cmd/remohop)
# The lab's middlebox: proxies, a TLS inspection, a captive portal, certificates.
LABPROXY=$LAB/labproxy
(cd "$ROOT" && CGO_ENABLED=0 go build -o "$LABPROXY" ./test/natlab/labproxy)

# root_snapshot: the host-global state that nothing in the lab may change.
# Everything the lab does happens inside the sd-* namespaces, but some state
# is shared with the root namespace even from there: files under /etc (the
# hosts file, resolv.conf unless /etc/netns/NS has one), and services on the
# system bus. systemd-resolved is the dangerous one: `resolvectl dns remohop0`
# in a namespace sends the interface's index, which resolved applies to the
# root-namespace interface with that number (on a CI runner: index 2, eth0,
# the runner's uplink, which then loses DNS and with it GitHub).
root_snapshot() {
	echo '# interfaces'; ip -o link show | awk -F': ' '{print $2}' | sed 's/@.*//' | sort
	echo '# routes'; ip route show table all | grep -Ev '^(local|broadcast|multicast) |^(ff00|fe80)::|proto ra' | sort
	echo '# rules'; ip rule
	echo '# firewall'; iptables-save 2>/dev/null | grep -v '^#' | sed 's/\[[0-9]*:[0-9]*\]//' || true
	echo '# forwarding'; cat /proc/sys/net/ipv4/ip_forward
	if command -v resolvectl >/dev/null && resolvectl status >/dev/null 2>&1; then
		echo '# systemd-resolved'; resolvectl dns; resolvectl domain; resolvectl default-route 2>/dev/null || true
	fi
	echo '# /etc/hosts'; cat /etc/hosts
	echo '# /etc/resolv.conf'; cat /etc/resolv.conf 2>/dev/null || true
}
# Azure runners can hot-plug an accelerated-networking virtual function
# (enP<bus>s<slot>, a slave of eth0 with no address or routes of its own)
# at any time; it is not the lab's doing.
root_state() { root_snapshot | grep -Ev '\<enP[0-9]+s[0-9]+\>' || true; }
root_state >"$LAB/root.before"

root_same() { # mode
	root_state >"$LAB/root.after"
	if diff -u "$LAB/root.before" "$LAB/root.after" >"$LAB/root.diff"; then
		ok "$1: the root namespace and the host's DNS settings are exactly as before"
	else
		fail "$1: changed the root namespace or host-global files"; sed 's/^/         /' "$LAB/root.diff" | head -40
	fi
}
# The lab's namespaces have no way to whatever proxy this machine uses.
unset HTTP_PROXY HTTPS_PROXY ALL_PROXY NO_PROXY http_proxy https_proxy all_proxy no_proxy

link() { # nsA ifA addrA nsB ifB [addrB]: a veth pair between two namespaces
	ip link add "x-$1-$2" type veth peer name "y-$4-$5"
	ip link set "x-$1-$2" netns "$1" name "$2"
	ip link set "y-$4-$5" netns "$4" name "$5"
	ip -n "$1" addr add "$3" dev "$2"
	ip -n "$1" link set "$2" up
	[ -z "${6:-}" ] || ip -n "$4" addr add "$6" dev "$5"
	ip -n "$4" link set "$5" up
}

lab_up() { # mode
	teardown
	local n r
	for n in "${NS[@]}"; do ip netns add "$n"; ip -n "$n" link set lo up; done
	ip -n sd-inet link add br0 type bridge
	ip -n sd-inet addr add 100.64.0.1/24 dev br0
	ip -n sd-inet link set br0 up
	for r in sd-ispA sd-ispB sd-natA sd-natB; do
		ip netns exec $r sysctl -qw net.ipv4.ip_forward=1
	done
	# provider routers on the internet segment
	link sd-ispA upl 100.64.0.2/24 sd-inet pA; ip -n sd-inet link set pA master br0
	link sd-ispB upl 100.64.0.3/24 sd-inet pB; ip -n sd-inet link set pB master br0
	# NAT routers behind their providers
	link sd-natA wan 100.65.1.2/24 sd-ispA dwn 100.65.1.1/24
	link sd-natB wan 100.65.2.2/24 sd-ispB dwn 100.65.2.1/24
	ip -n sd-natA route add default via 100.65.1.1
	ip -n sd-natB route add default via 100.65.2.1
	ip -n sd-ispA route add 100.65.2.0/24 via 100.64.0.3
	ip -n sd-ispB route add 100.65.1.0/24 via 100.64.0.2
	ip -n sd-inet route add 100.65.1.0/24 via 100.64.0.2
	ip -n sd-inet route add 100.65.2.0/24 via 100.64.0.3
	# LANs
	link sd-natA lan 192.168.1.1/24 sd-host eth0 192.168.1.2/24
	link sd-natB lan 192.168.2.1/24 sd-cli eth0 192.168.2.2/24
	ip -n sd-host route add default via 192.168.1.1
	ip -n sd-cli route add default via 192.168.2.1
	local kind
	for r in sd-natA sd-natB; do
		# NAT_A and NAT_B (cone or symmetric) choose one side's NAT.
		kind=$1
		if [ $r = sd-natA ]; then kind=${NAT_A:-$1}; else kind=${NAT_B:-$1}; fi
		if [ "$kind" = symmetric ]; then
			ip netns exec $r iptables -t nat -A POSTROUTING -o wan -j MASQUERADE --random-fully
		else
			ip netns exec $r iptables -t nat -A POSTROUTING -o wan -j MASQUERADE
		fi
		ip netns exec $r iptables -A FORWARD -i wan -o lan -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
		ip netns exec $r iptables -A FORWARD -i wan -o lan -j DROP
		if [ "$1" != permissive ]; then
			ip netns exec $r iptables -A INPUT -i wan -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
			ip netns exec $r iptables -A INPUT -i wan -j DROP
		fi
	done
}

# Run remohop as the client. `ip netns exec` gives each invocation a private mount
# namespace, so anything that must see a FUSE mount runs in one invocation.
cli()      { ip netns exec sd-cli env REMOHOP_CONFIG_DIR="$LAB/cfg-cli" REMOHOP_SIGNAL=$SIGNAL "$@"; }
remohop()      { cli "$REMOHOP" "$@"; }
remohop_pass() { cli env REMOHOP_PASSWORD=$PASSWORD "$REMOHOP" "$@"; }

start_services() {
	stop_all
	rm -rf "$LAB"/cfg-* "$LAB"/*.log "$LAB/work"
	mkdir -p "$LAB/cfg-signal" "$LAB/cfg-host" "$LAB/cfg-cli" "$LAB/work/remote" "$LAB/work/mnt"
	ip netns exec sd-inet env REMOHOP_CONFIG_DIR="$LAB/cfg-signal" \
		"$REMOHOP" signal --listen $SIGNAL --data "$LAB/cfg-signal" ${RELAY:+--relay} ${WS:+--ws-listen 100.64.0.1:8080} ${SIGNAL_FLAGS:-} >"$LAB/signal.log" 2>&1 </dev/null &
	sleep 1
	# BEFORE_HOST runs once the server is up, before the host registers.
	[ -z "${BEFORE_HOST:-}" ] || "$BEFORE_HOST" || fail "$BEFORE_HOST"
	# HOST_SIGNAL names the server to the host otherwise than by address,
	# HOST_ENV adds to its environment.
	ip netns exec sd-host env REMOHOP_CONFIG_DIR="$LAB/cfg-host" ${HOST_WS:+REMOHOP_SIGNAL_WS=$WSURL} ${HOST_ENV:-} \
		"$REMOHOP" -v host --signal "${HOST_SIGNAL:-$SIGNAL}" --password $PASSWORD >"$LAB/host.log" 2>&1 </dev/null &
	local i
	for i in $(seq 1 100); do
		grep -q 'ID:' "$LAB/host.log" 2>/dev/null && break
		sleep 0.2
	done
	ID=$(grep -m1 'ID:' "$LAB/host.log" | tr -dc 0-9)
	[ -n "$ID" ] || { cat "$LAB/host.log"; echo "natlab: host did not register" >&2; exit 1; }
}

check() { # description command...
	local what=$1; shift
	if "$@" >"$LAB/out.txt" 2>&1; then ok "$what"; else fail "$what"; sed 's/^/         /' "$LAB/out.txt" | head -20; fi
}

test_cone() {
	say "cone NATs (home-router style): every feature over a punched path"
	lab_up cone; start_services
	local W=$LAB/work

	remohop_pass "$ID" ping -c 3 >"$LAB/ping.txt" 2>&1 || true
	if grep -q 'punched path' "$LAB/ping.txt"; then ok "ping over a punched path"; else fail "ping"; cat "$LAB/ping.txt"; fi

	check "pair" remohop_pass "$ID" pair --name lab
	check "passwordless reconnect by alias" remohop lab ping -c 1

	local out code=0
	out=$(remohop lab shell -c 'echo from-host; exit 7' 2>&1) || code=$?
	if [ "$out" = from-host ] && [ "$code" = 7 ]; then ok "shell -c output and exit code"; else fail "shell -c (out=$out code=$code)"; fi

	check "info" remohop lab info

	local job
	job=$(remohop lab spawn --name ticker 'for i in 1 2 3; do echo tick $i; sleep 0.2; done; exit 4' 2>/dev/null)
	code=0; out=$(remohop lab logs -f "$job" 2>&1) || code=$?
	if [ "$(echo "$out" | wc -l)" = 3 ] && [ "$code" = 4 ]; then ok "spawn + logs -f with the job's exit code"; else fail "spawn/logs (code=$code)"; fi

	echo served-from-host-lan >"$W/remote/index.html"
	ip netns exec sd-host python3 -m http.server 8080 --bind 127.0.0.1 --directory "$W/remote" >/dev/null 2>&1 </dev/null &
	sleep 1
	check "forward -b" remohop lab forward -b 18080:8080
	out=$(cli curl -s --max-time 5 http://127.0.0.1:18080/index.html || true)
	if [ "$out" = served-from-host-lan ]; then ok "HTTP through the forward"; else fail "forward data path (got '$out')"; fi
	check "stop background commands" remohop stop --all

	head -c 20000000 /dev/urandom >"$W/big.bin"
	check "cp upload" remohop lab cp "$W/big.bin" ":$W/remote/big.bin"
	check "cp download" remohop lab cp ":$W/remote/big.bin" "$W/back.bin"
	if cmp -s "$W/big.bin" "$W/back.bin" && cmp -s "$W/big.bin" "$W/remote/big.bin"; then ok "20 MB round trip is byte-identical"; else fail "cp integrity"; fi

	mkdir -p "$W/remote/proj/src"
	echo 'package main' >"$W/remote/proj/src/main.go"
	echo noise >"$W/remote/proj/debug.log"
	check "sync with an exclude" remohop lab sync --exclude '*.log' ":$W/remote/proj" "$W/proj"
	if [ -f "$W/proj/src/main.go" ] && [ ! -e "$W/proj/debug.log" ]; then ok "sync mirrored the tree without the excluded file"; else fail "sync result"; fi

	if [ -e /dev/fuse ]; then
		cat >"$LAB/mount.sh" <<-EOF
			set -e
			$REMOHOP lab mount :$W/remote/proj $W/mnt
			grep -q 'package main' $W/mnt/src/main.go
			echo edited-through-mount >>$W/mnt/src/main.go
			$REMOHOP umount $W/mnt
		EOF
		check "FUSE mount: read and write through the kernel" cli bash "$LAB/mount.sh"
		if grep -q edited-through-mount "$W/remote/proj/src/main.go"; then ok "the write reached the host"; else fail "mount write"; fi
	else
		echo "   skip  FUSE mount (/dev/fuse not available)"
	fi

	check "clip set" remohop lab clip set natlab-clipboard
	out=$(remohop lab clip get 2>/dev/null || true)
	if [ "$out" = natlab-clipboard ]; then ok "clip get"; else fail "clip get (got '$out')"; fi
}

test_symmetric() {
	say "symmetric NATs on both sides: must fail with a clear diagnostic"
	lab_up symmetric; start_services
	local start=$SECONDS code=0
	remohop_pass "$ID" ping -c 1 >"$LAB/sym.txt" 2>&1 || code=$?
	local took=$((SECONDS - start))
	if [ "$code" = 255 ] && grep -qi 'symmetric' "$LAB/sym.txt" && [ "$took" -le 4 ]; then
		ok "refused with the symmetric-NAT diagnostic after ${took}s"
	else
		fail "expected a fast exit 255 with a symmetric-NAT diagnostic (exit $code after ${took}s)"; cat "$LAB/sym.txt"
	fi
}

test_permissive() {
	say "NATs that accept unsolicited WAN input: punching relies on low-TTL priming"
	lab_up permissive
	local okc=0 i
	for i in 1 2 3 4 5; do
		start_services
		if remohop_pass "$ID" ping -c 1 >"$LAB/perm.txt" 2>&1; then okc=$((okc + 1)); fi
	done
	if [ "$okc" = 5 ]; then
		ok "punched 5 of 5 attempts"
	else
		fail "punched $okc of 5 attempts"; sed 's/^/         /' "$LAB/perm.txt" | head -3
	fi
}

test_relay() {
	say "symmetric NATs with the rendezvous server's relay enabled"
	lab_up symmetric
	RELAY=1 start_services
	local code=0
	remohop_pass "$ID" ping -c 2 >"$LAB/relay.txt" 2>&1 || code=$?
	if [ "$code" = 0 ] && grep -q 'relayed path' "$LAB/relay.txt"; then
		ok "connected over a relayed path, and says so"
	else
		fail "relayed ping (exit $code)"; cat "$LAB/relay.txt"
	fi
	local out; code=0
	out=$(remohop_pass "$ID" shell -c 'echo via-relay; exit 5' 2>/dev/null) || code=$?
	if [ "$out" = via-relay ] && [ "$code" = 5 ]; then ok "shell -c through the relay"; else fail "shell -c through the relay (out=$out code=$code)"; fi
	code=0
	cli env REMOHOP_RELAY=0 REMOHOP_PASSWORD=$PASSWORD "$REMOHOP" "$ID" ping -c 1 >"$LAB/relay-off.txt" 2>&1 || code=$?
	if [ "$code" = 255 ]; then ok "a client with relays turned off refuses it"; else fail "REMOHOP_RELAY=0 (exit $code)"; cat "$LAB/relay-off.txt"; fi

	say "public-server limits: one relayed session per address, monthly usage"
	RELAY=1 SIGNAL_FLAGS="--relay-per-source 1 --relay-kbps 2000 --relay-monthly-gb 1" start_services
	check "a long-lived relayed session (forward -b)" remohop_pass "$ID" forward -b 18081:22
	code=0; remohop_pass "$ID" ping -c 1 >"$LAB/persrc.txt" 2>&1 || code=$?
	if [ "$code" != 0 ] && grep -q 'already has 1 relayed session' "$LAB/persrc.txt"; then ok "a second session from the same address is refused and says why"; else fail "per-address cap (exit $code)"; cat "$LAB/persrc.txt"; fi
	check "stop the forward" remohop stop --all
	sleep 0.5
	check "the slot is free again as soon as the session closed" remohop_pass "$ID" ping -c 1
	if grep -q 'relay: on (.*1 per address.*relayed this month of 1.00 GB' "$LAB/signal.log"; then ok "the startup line shows the per-address cap and the budget"; else fail "startup line"; grep 'relay:' "$LAB/signal.log"; fi
	pids=$(ip netns pids sd-inet); kill $pids 2>/dev/null; sleep 1
	out=$(ip netns exec sd-inet "$REMOHOP" signal --status --data "$LAB/cfg-signal" --relay-monthly-gb 1 2>&1 || true)
	if echo "$out" | grep -q 'relay usage' && ! echo "$out" | grep -q '(0 bytes)'; then ok "remohop signal --status shows the bytes relayed this month"; else fail "--status"; echo "$out" | sed 's/^/         /'; fi

	say "cone NATs, but UDP between the peers blocked by the client's firewall: relay hint"
	lab_up cone
	RELAY=1 start_services
	ip netns exec sd-natB iptables -I FORWARD -i lan -p udp -d 100.65.1.0/24 -j DROP
	local t0=$SECONDS t1 t2
	code=0; remohop_pass "$ID" ping -c 1 >"$LAB/hint1.txt" 2>&1 || code=$?
	t1=$((SECONDS - t0))
	if [ "$code" = 0 ] && grep -q 'relayed path' "$LAB/hint1.txt"; then ok "first command: punch failed, relayed after ${t1}s"; else fail "first relayed ping (exit $code)"; cat "$LAB/hint1.txt"; fi
	t0=$SECONDS; code=0; remohop_pass "$ID" ping -c 1 >"$LAB/hint2.txt" 2>&1 || code=$?
	t2=$((SECONDS - t0))
	if [ "$code" = 0 ] && grep -q 'relayed path' "$LAB/hint2.txt" && [ "$t2" -le 3 ]; then
		ok "next command went to the relay at once (${t2}s instead of ${t1}s)"
	else fail "hinted ping (exit $code, ${t2}s)"; cat "$LAB/hint2.txt"; fi
}

# ---- websocket bridge ----------------------------------------------------
# block_udp ROUTER [DEST:PORT...]: the NAT router forwards no UDP from its
# LAN but DNS, and TCP only to the given destinations ("-" for none),
# dropping UDP silently the way a corporate firewall does. Without
# arguments it unblocks.
block_udp() {
	local r=$1 d; shift
	if ! ip netns exec "$r" iptables -L sdws -n >/dev/null 2>&1; then
		ip netns exec "$r" iptables -N sdws
		ip netns exec "$r" iptables -I FORWARD 1 -i lan -j sdws
	fi
	ip netns exec "$r" iptables -F sdws
	[ $# -gt 0 ] || return 0
	ip netns exec "$r" iptables -A sdws -p udp --dport 53 -j RETURN
	ip netns exec "$r" iptables -A sdws -p udp -j DROP
	for d in "$@"; do
		[ "$d" != - ] || continue
		ip netns exec "$r" iptables -A sdws -p tcp -d "${d%:*}" --dport "${d#*:}" -j RETURN
	done
	ip netns exec "$r" iptables -A sdws -p tcp -j REJECT --reject-with tcp-reset
}

# A minimal HTTP CONNECT proxy that logs every tunnel it opens.
write_proxy() {
	cat >"$LAB/proxy.py" <<-'EOF'
		import socket, sys, threading
		def pipe(a, b):
		    try:
		        while True:
		            d = a.recv(65536)
		            if not d: break
		            b.sendall(d)
		    except OSError: pass
		    finally:
		        for s in (a, b):
		            try: s.shutdown(socket.SHUT_RDWR)
		            except OSError: pass
		def handle(c):
		    f = c.makefile('rb')
		    line = f.readline().decode()
		    while f.readline() not in (b'\r\n', b'\n', b''): pass
		    method, target = line.split()[:2]
		    if method != 'CONNECT':
		        c.sendall(b'HTTP/1.1 405 Method Not Allowed\r\n\r\n'); c.close(); return
		    print('CONNECT', target, flush=True)
		    host, port = target.rsplit(':', 1)
		    u = socket.create_connection((host, int(port)))
		    c.sendall(b'HTTP/1.1 200 Connection established\r\n\r\n')
		    threading.Thread(target=pipe, args=(c, u), daemon=True).start()
		    pipe(u, c)
		ls = socket.socket(); ls.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
		ls.bind((sys.argv[1], int(sys.argv[2]))); ls.listen(64)
		while True:
		    c, _ = ls.accept()
		    threading.Thread(target=handle, args=(c,), daemon=True).start()
	EOF
}

ws_ping() { # description [env...]: a ping that must go over the websocket bridge
	local what=$1 code=0; shift
	cli env REMOHOP_SIGNAL_WS=$WSURL REMOHOP_PASSWORD=$PASSWORD "$@" "$REMOHOP" "$ID" ping -c 2 >"$LAB/ws.txt" 2>&1 || code=$?
	if [ "$code" = 0 ] && grep -q "${WANT_PATH:-relayed path (websocket)}" "$LAB/ws.txt"; then ok "$what"; else fail "$what (exit $code)"; sed 's/^/         /' "$LAB/ws.txt" | head -8; fi
}

test_wsrelay() {
	say "UDP blocked, only HTTP(S) out: the rendezvous server's websocket bridge"
	lab_up cone
	RELAY=1 WS=1 start_services
	local W=$LAB/work out code
	block_udp sd-natB 100.64.0.1:8080
	if cli timeout 3 "$REMOHOP" "$ID" ping -c 1 >/dev/null 2>&1; then fail "the client reached the host with UDP blocked and no bridge (lab broken)"; fi

	local t0=$SECONDS
	ws_ping "UDP blocked: fell back to the websocket bridge and connected through the relay"
	if [ $((SECONDS - t0)) -le 9 ]; then ok "the dial with the fallback took $((SECONDS - t0))s"; else fail "the dial with the fallback took $((SECONDS - t0))s"; fi
	out=$(cli env REMOHOP_SIGNAL_WS=$WSURL REMOHOP_PASSWORD=$PASSWORD "$REMOHOP" "$ID" shell -c 'echo via-ws; exit 6' 2>/dev/null) || code=$?
	if [ "$out" = via-ws ] && [ "${code:-0}" = 6 ]; then ok "shell -c over the bridge"; else fail "shell -c over the bridge (out=$out code=${code:-0})"; fi
	head -c 2000000 /dev/urandom >"$W/ws.bin"
	check "cp upload over the bridge" cli env REMOHOP_SIGNAL_WS=$WSURL REMOHOP_PASSWORD=$PASSWORD "$REMOHOP" "$ID" cp "$W/ws.bin" ":$W/remote/ws.bin"
	check "cp download over the bridge" cli env REMOHOP_SIGNAL_WS=$WSURL REMOHOP_PASSWORD=$PASSWORD "$REMOHOP" "$ID" cp ":$W/remote/ws.bin" "$W/ws.back"
	if cmp -s "$W/ws.bin" "$W/ws.back"; then ok "2 MB round trip over the bridge is byte-identical"; else fail "cp integrity over the bridge"; fi
	t0=$SECONDS
	WANT_PATH="relayed path (websocket)" ws_ping "REMOHOP_TRANSPORT=ws skips the UDP attempt" REMOHOP_TRANSPORT=ws
	if [ $((SECONDS - t0)) -le 3 ]; then ok "forced websocket dial took $((SECONDS - t0))s"; else fail "forced websocket dial took $((SECONDS - t0))s"; fi

	# Only a CONNECT proxy gets out.
	write_proxy
	ip netns exec sd-natB python3 "$LAB/proxy.py" 192.168.2.1 3128 >"$LAB/proxy.log" 2>&1 </dev/null &
	sleep 0.5
	block_udp sd-natB -
	ws_ping "only an HTTP CONNECT proxy gets out: through it to the bridge" HTTP_PROXY=http://192.168.2.1:3128 HTTPS_PROXY=http://192.168.2.1:3128
	if grep -q 'CONNECT 100.64.0.1:8080' "$LAB/proxy.log"; then ok "the proxy carried the websocket"; else fail "proxy not used"; cat "$LAB/proxy.log"; fi
	code=0
	cli env REMOHOP_SIGNAL_WS=$WSURL REMOHOP_PASSWORD=$PASSWORD REMOHOP_RELAY=0 HTTP_PROXY=http://192.168.2.1:3128 "$REMOHOP" "$ID" ping -c 1 >"$LAB/ws-norelay.txt" 2>&1 || code=$?
	if [ "$code" = 255 ] && grep -q 'relaying is turned off' "$LAB/ws-norelay.txt"; then ok "a client with relays turned off refuses the bridge's relay"; else fail "REMOHOP_RELAY=0 over the bridge (exit $code)"; cat "$LAB/ws-norelay.txt"; fi

	# The host's UDP is blocked too: both sides on the bridge.
	block_udp sd-natB 100.64.0.1:8080
	block_udp sd-natA 100.64.0.1:8080
	HOST_WS=1 RELAY=1 WS=1 start_services
	if grep -q 'websocket bridge' "$LAB/host.log"; then ok "a host with UDP blocked registered through the bridge"; else fail "host registration through the bridge"; tail -5 "$LAB/host.log"; fi
	ws_ping "both sides on the bridge"
	# Only the host's: a client on UDP reaches it through the relay.
	block_udp sd-natB
	WANT_PATH="relayed path" ws_ping "client on UDP to a host on the bridge"
	if host_status=$(ip netns exec sd-host env REMOHOP_CONFIG_DIR="$LAB/cfg-host" "$REMOHOP" host status 2>&1) && echo "$host_status" | grep -q 'websocket'; then ok "remohop host status says websocket"; else fail "host status"; echo "$host_status" | sed 's/^/         /'; fi
	if grep -q 'websocket bridge opened' "$LAB/signal.log"; then ok "the server logged the bridge connections"; else fail "signal log"; fi
	block_udp sd-natA
}

# ---- VPN ---------------------------------------------------------------
# A machine on a second LAN of the host (192.168.3.0/24) that the client has
# no way to reach except through `remohop <ID> vpn up --route`, and a web server
# on the internet segment whose access log shows where requests come from.
host_ns() { ip netns exec sd-host env REMOHOP_CONFIG_DIR="$LAB/cfg-host" "$@"; }

# snapshot NS: everything a tunnel may touch, in a form that compares.
snapshot() {
	ip -n "$1" -o link show | awk '{print $2}' | sort
	ip -n "$1" route show table all | sort
	ip -n "$1" rule | sort
	ip netns exec "$1" iptables-save 2>/dev/null | grep -v '^#' | sed 's/\[[0-9]*:[0-9]*\]//' || true
	ip netns exec "$1" nft list ruleset 2>/dev/null || true
	ip netns exec "$1" sh -c 'grep -H . /proc/sys/net/ipv4/conf/*/forwarding /proc/sys/net/ipv4/ip_forward'
}

same() { # description before-file ns
	snapshot "$3" >"$LAB/after.txt"
	if diff -u "$2" "$LAB/after.txt" >"$LAB/diff.txt"; then ok "$1"; else fail "$1"; sed 's/^/         /' "$LAB/diff.txt" | head -30; fi
}

wait_gone() { # ns [tenths]: wait for the tunnel interface to disappear
	local i
	for i in $(seq 1 "${2:-50}"); do ip -n "$1" -o link show | grep >/dev/null ' remohop[0-9]' || return 0; sleep 0.1; done
	return 1
}

vpn_round() { # firewall-backend
	local fw=$1 out code
	say "VPN ($fw on the host): tunnel, routed LAN, clean removal"
	lab_up cone
	ip netns add sd-lan 2>/dev/null || true; ip -n sd-lan link set lo up
	link sd-host eth1 192.168.3.1/24 sd-lan eth0 192.168.3.50/24
	export REMOHOP_VPN_FIREWALL=$fw
	start_services
	mkdir -p "$LAB/www-lan" "$LAB/www-inet"
	echo from-the-hosts-lan >"$LAB/www-lan/index.html"; echo from-the-internet >"$LAB/www-inet/index.html"
	ip netns exec sd-lan python3 -m http.server 8080 --bind 192.168.3.50 --directory "$LAB/www-lan" >"$LAB/lan-http.log" 2>&1 </dev/null &
	ip netns exec sd-inet python3 -m http.server 8081 --bind 100.64.0.1 --directory "$LAB/www-inet" >"$LAB/inet-http.log" 2>&1 </dev/null &
	sleep 0.7
	check "pair" remohop_pass "$ID" pair --name lab
	# A machine where iptables has ever been used has its (empty) built-in
	# chains; create them so that before and after compare like with like.
	for t in filter nat; do ip netns exec sd-host iptables -t $t -L -n >/dev/null; ip netns exec sd-host iptables -t $t -N natlab-x; ip netns exec sd-host iptables -t $t -X natlab-x; done
	ip netns exec sd-host iptables -A FORWARD -j ACCEPT; ip netns exec sd-host iptables -D FORWARD -j ACCEPT
	ip netns exec sd-host iptables -t nat -A POSTROUTING -j ACCEPT; ip netns exec sd-host iptables -t nat -D POSTROUTING -j ACCEPT
	snapshot sd-cli >"$LAB/cli.before"; snapshot sd-host >"$LAB/host.before"

	if cli curl -s --max-time 2 http://192.168.3.50:8080/ >/dev/null 2>&1; then fail "the host's LAN is reachable without a tunnel (lab broken)"; fi

	# --- plain tunnel plus a routed LAN, in the background
	check "vpn up --route 192.168.3.0/24 -b" remohop lab vpn up --route 192.168.3.0/24 -b
	sed 's/^/         /' "$LAB/out.txt"
	check "remohop vpn lists the tunnel" sh -c "ip netns exec sd-cli env REMOHOP_CONFIG_DIR=$LAB/cfg-cli $REMOHOP vpn | grep >/dev/null 'remohop0 10.77.0.2 -> 10.77.0.1'"
	check "ping the host over the tunnel (10.77.0.1)" cli python3 -c "
import socket,struct,os,time,sys
s=socket.socket(socket.AF_INET,socket.SOCK_RAW,socket.IPPROTO_ICMP); s.settimeout(2)
p=struct.pack('!BBHHH',8,0,0,os.getpid()&0xffff,1)+b'x'*32
c=sum(struct.unpack('!%dH'%(len(p)//2),p)); c=(c>>16)+(c&0xffff); c=~(c+(c>>16))&0xffff
s.sendto(p[:2]+struct.pack('!H',c)+p[4:],('10.77.0.1',0))
while True:
  d,a=s.recvfrom(200)
  if a[0]=='10.77.0.1' and d[20]==0: sys.exit(0)"
	out=$(cli curl -s --max-time 5 http://192.168.3.50:8080/ || true)
	if [ "$out" = from-the-hosts-lan ]; then ok "HTTP to 192.168.3.50 on the host's LAN through the tunnel"; else fail "HTTP through the tunnel (got '$out')"; fi
	if grep -q '^192.168.3.1 ' "$LAB/lan-http.log"; then ok "the LAN machine sees the host's address (masquerade)"; else fail "masquerade"; cat "$LAB/lan-http.log"; fi
	head -c 3000000 /dev/urandom >"$LAB/www-lan/big.bin"
	cli curl -s --max-time 20 -o "$LAB/big.out" http://192.168.3.50:8080/big.bin || true
	if cmp -s "$LAB/www-lan/big.bin" "$LAB/big.out"; then ok "3 MB over TCP through the tunnel is byte-identical (MSS clamp)"; else fail "bulk transfer through the tunnel"; fi
	if cli curl -s --max-time 2 http://100.64.0.1:8081/ >/dev/null && ! grep -q '100.65.1.2' "$LAB/inet-http.log"; then ok "traffic that was not routed stays off the tunnel"; else fail "unrouted traffic went through the tunnel"; fi
	# the LAN machine cannot open connections into the tunnel
	ip -n sd-lan route add 10.77.0.0/16 via 192.168.3.1
	out=$(ip netns exec sd-lan python3 -c "import socket;s=socket.socket();s.settimeout(1.5);s.connect(('10.77.0.2',22))" 2>&1 | tail -1 || true)
	if echo "$out" | grep >/dev/null 'timed out'; then ok "the host does not forward new connections into the tunnel"; else fail "LAN reached into the tunnel: $out"; ip netns exec sd-host iptables -S FORWARD -v 2>/dev/null | sed 's/^/         /'; fi
	check "a second vpn up to the same host is refused" sh -c "! ip netns exec sd-cli env REMOHOP_CONFIG_DIR=$LAB/cfg-cli REMOHOP_SIGNAL=$SIGNAL $REMOHOP lab vpn up"
	check "vpn down" remohop lab vpn down
	wait_gone sd-cli; wait_gone sd-host; sleep 0.3
	same "client: interface, routes and rules exactly as before" "$LAB/cli.before" sd-cli
	same "host: interface, routes, firewall and forwarding exactly as before" "$LAB/host.before" sd-host

	# --- the host refuses to be an exit until its owner says so
	code=0; remohop lab vpn up --exit >"$LAB/out.txt" 2>&1 || code=$?
	if [ "$code" != 0 ] && grep -q 'remohop config vpn-exit on' "$LAB/out.txt"; then ok "--exit refused while vpn-exit is off"; else fail "--exit with vpn-exit off (exit $code)"; cat "$LAB/out.txt"; fi
	code=0; remohop lab vpn up --route 100.64.0.0/24 >"$LAB/out.txt" 2>&1 || code=$?
	if [ "$code" != 0 ] && grep -q 'beyond the host' "$LAB/out.txt"; then ok "a route beyond the host's networks refused while vpn-exit is off"; else fail "non-local route (exit $code)"; cat "$LAB/out.txt"; fi
	host_ns "$REMOHOP" config feature vpn off
	code=0; remohop lab vpn up >"$LAB/out.txt" 2>&1 || code=$?
	if [ "$code" != 0 ] && grep -q 'feature "vpn"' "$LAB/out.txt"; then ok "vpn refused while the feature is off"; else fail "feature off (exit $code)"; cat "$LAB/out.txt"; fi
	host_ns "$REMOHOP" config feature vpn on
	same "client unchanged by the refusals" "$LAB/cli.before" sd-cli
	same "host unchanged by the refusals" "$LAB/host.before" sd-host

	# --- exit: all traffic through the host
	host_ns "$REMOHOP" config vpn-exit on
	: >"$LAB/inet-http.log"
	cli curl -s --max-time 3 http://100.64.0.1:8081/ >/dev/null
	check "vpn up --exit -b" remohop lab vpn up --exit -b
	sed 's/^/         /' "$LAB/out.txt"
	out=$(cli curl -s --max-time 5 http://100.64.0.1:8081/ || true)
	if [ "$out" = from-the-internet ] && [ "$(grep -c '^100.65.2.2 ' "$LAB/inet-http.log")" = 1 ] && [ "$(grep -c '^100.65.1.2 ' "$LAB/inet-http.log")" = 1 ]; then
		ok "internet server saw the client's NAT before and the HOST's NAT (100.65.1.2) with --exit"
	else fail "exit traffic"; cat "$LAB/inet-http.log"; fi
	check "the session itself is still up (shell over it)" remohop lab shell -c true
	if cli ip route get 192.168.2.1 | grep >/dev/null 'dev eth0'; then ok "the client's own LAN stays off the tunnel"; else fail "LAN route"; fi

	# --- kill -9 the client: nothing may stay, at the latest after the next remohop
	local pid
	pid=$(ip netns exec sd-cli env REMOHOP_CONFIG_DIR="$LAB/cfg-cli" "$REMOHOP" vpn --json | python3 -c 'import json,sys; print(json.load(sys.stdin)[0]["pid"])')
	kill -9 "$pid"; wait_gone sd-cli; local t0=$SECONDS
	if wait_gone sd-host 250; then ok "host removed its tunnel $((SECONDS - t0))s after the client was killed"; else fail "host tunnel still there 25s after the client died"; fi
	sleep 0.5
	same "host cleaned up by itself when the client was killed" "$LAB/host.before" sd-host
	grep -i 'vpn' "$LAB/host.log" | tail -6 | sed 's/^/         host.log: /'
	if cli ip route | grep >/dev/null '100.65.1.2'; then ok "(the killed client left its exception route, as expected)"; fi
	remohop vpn >/dev/null 2>&1 || true
	same "client: the next remohop start removed what the killed one left" "$LAB/cli.before" sd-cli

	# --- kill -9 the host while it forwards: the next host start cleans up
	check "vpn up --route again" remohop lab vpn up --route 192.168.3.0/24 -b
	cp "$LAB/host.log" "$LAB/host-before-kill.log" 2>/dev/null || true
	kill -9 $(ip netns pids sd-host) 2>/dev/null; sleep 0.5
	if snapshot sd-host | grep >/dev/null 'remohop'; then ok "(the killed host left its firewall rules, as expected)"; else fail "expected leftovers after kill -9 of the host"; grep -i vpn "$LAB/host-before-kill.log" | tail -5 | sed 's/^/         /'; fi
	t0=$SECONDS
	if wait_gone sd-cli 250; then ok "client removed its tunnel $((SECONDS - t0))s after the host was killed"; else fail "client tunnel still there 25s after the host died"; fi
	for i in $(seq 1 100); do ip netns exec sd-cli env REMOHOP_CONFIG_DIR="$LAB/cfg-cli" "$REMOHOP" vpn | grep >/dev/null 'no VPN' && break; sleep 0.2; done
	same "client cleaned up after losing the session" "$LAB/cli.before" sd-cli
	host_ns "$REMOHOP" vpn >/dev/null 2>&1 || true
	same "host: the next remohop start removed what the killed host left" "$LAB/host.before" sd-host
	unset REMOHOP_VPN_FIREWALL
}

test_vpn() { local fw; for fw in ${VPN_FW:-iptables nft}; do vpn_round "$fw"; done; }

# ---- Tailscale coexistence ---------------------------------------------
# A fake tailnet: a veth pair named tailscale0 straight between the host and
# the client, with 100.100.7.x addresses and a slow link, plus stub
# `tailscale status --json` files. The punched path through the NATs is
# faster, so only the preference for tailnet candidates makes the session
# take the tailnet.
tailnet_status() { # self-ip peer-ip
	cat <<-EOF
		{"Version": "0.0.0-natlab", "BackendState": "Running", "TailscaleIPs": ["$1"],
		 "Self": {"HostName": "self", "DNSName": "self.tail0000.ts.net.", "OS": "linux", "TailscaleIPs": ["$1"], "Online": true},
		 "MagicDNSSuffix": "tail0000.ts.net", "CurrentTailnet": {"Name": "natlab", "MagicDNSSuffix": "tail0000.ts.net", "MagicDNSEnabled": true},
		 "Peer": {"nodekey:1": {"HostName": "other", "DNSName": "other.tail0000.ts.net.", "OS": "linux", "TailscaleIPs": ["$2"], "Online": true}}}
	EOF
}

test_tailnet() {
	say "Tailscale: a shared tailnet is preferred over a punched path"
	lab_up cone
	ip link add x-ts type veth peer name y-ts
	ip link set x-ts netns sd-host name tailscale0
	ip link set y-ts netns sd-cli name tailscale0
	ip -n sd-host addr add 100.100.7.1 peer 100.100.7.2/32 dev tailscale0
	ip -n sd-cli addr add 100.100.7.2 peer 100.100.7.1/32 dev tailscale0
	ip -n sd-host link set tailscale0 up; ip -n sd-cli link set tailscale0 up
	# A slow tailnet (96 kbit/s, as through a congested relay): its QUIC
	# handshake takes a good half second, the punched path's milliseconds.
	ip netns exec sd-host tc qdisc add dev tailscale0 root tbf rate 96kbit burst 1600 latency 2s
	ip netns exec sd-cli tc qdisc add dev tailscale0 root tbf rate 96kbit burst 1600 latency 2s
	tailnet_status 100.100.7.1 100.100.7.2 >"$LAB/ts-host.json"
	tailnet_status 100.100.7.2 100.100.7.1 >"$LAB/ts-cli.json"
	export REMOHOP_TAILSCALE_STATUS=$LAB/ts-host.json
	start_services
	unset REMOHOP_TAILSCALE_STATUS
	local code=0 out
	cli env REMOHOP_TAILSCALE_STATUS="$LAB/ts-cli.json" REMOHOP_PASSWORD=$PASSWORD "$REMOHOP" "$ID" ping -c 3 >"$LAB/ts.txt" 2>&1 || code=$?
	if [ "$code" = 0 ] && grep -q 'tailnet path .* -> 100.100.7.1:' "$LAB/ts.txt"; then ok "the session took the tailnet path (100.100.7.1)"; else fail "tailnet path (exit $code)"; cat "$LAB/ts.txt"; fi
	if grep -q 'path=tailnet' "$LAB/host.log"; then ok "the host classifies the session as tailnet"; else fail "host path"; grep 'session opened' "$LAB/host.log" | tail -2; fi
	code=0
	cli env REMOHOP_TAILSCALE=off REMOHOP_PASSWORD=$PASSWORD "$REMOHOP" "$ID" ping -c 1 >"$LAB/ts-off.txt" 2>&1 || code=$?
	if [ "$code" = 0 ] && grep -q 'punched path' "$LAB/ts-off.txt"; then ok "without the preference (REMOHOP_TAILSCALE=off) the faster punched path wins"; else fail "control without preference (exit $code)"; cat "$LAB/ts-off.txt"; fi
	# Symmetric NATs now: punching is hopeless, the tailnet still works.
	for r in sd-natA sd-natB; do
		ip netns exec $r iptables -t nat -F POSTROUTING
		ip netns exec $r iptables -t nat -A POSTROUTING -o wan -j MASQUERADE --random-fully
	done
	REMOHOP_TAILSCALE_STATUS=$LAB/ts-host.json start_services
	code=0
	cli env REMOHOP_TAILSCALE_STATUS="$LAB/ts-cli.json" REMOHOP_PASSWORD=$PASSWORD "$REMOHOP" "$ID" ping -c 1 >"$LAB/ts-sym.txt" 2>&1 || code=$?
	if [ "$code" = 0 ] && grep -q 'tailnet path' "$LAB/ts-sym.txt"; then ok "symmetric NATs on both sides: connected over the tailnet anyway"; else fail "tailnet through symmetric NATs (exit $code)"; cat "$LAB/ts-sym.txt"; fi
	out=$(cli env REMOHOP_TAILSCALE_STATUS="$LAB/ts-cli.json" "$REMOHOP" doctor --offline 2>&1 || true)
	if echo "$out" | grep -q 'running.*found via REMOHOP_TAILSCALE_STATUS' && echo "$out" | grep -q '100.100.7.2 (tailnet)'; then ok "remohop doctor reports the tailnet"; else fail "remohop doctor"; echo "$out" | sed 's/^/         /'; fi
}

# ---- remohop net: a mesh of three devices of one account --------------------
# A third device (charlie) behind its own NAT; alpha is sd-host (with the
# LAN 192.168.3.0/24 behind it), bravo is sd-cli.
mesh_lab_up() {
	lab_up cone
	link sd-ispC upl 100.64.0.4/24 sd-inet pC; ip -n sd-inet link set pC master br0
	link sd-natC wan 100.65.3.2/24 sd-ispC dwn 100.65.3.1/24
	ip netns exec sd-ispC sysctl -qw net.ipv4.ip_forward=1
	ip netns exec sd-natC sysctl -qw net.ipv4.ip_forward=1
	ip -n sd-natC route add default via 100.65.3.1
	ip -n sd-ispC route add 100.65.1.0/24 via 100.64.0.2
	ip -n sd-ispC route add 100.65.2.0/24 via 100.64.0.3
	ip -n sd-ispA route add 100.65.3.0/24 via 100.64.0.4
	ip -n sd-ispB route add 100.65.3.0/24 via 100.64.0.4
	ip -n sd-inet route add 100.65.3.0/24 via 100.64.0.4
	link sd-natC lan 192.168.4.1/24 sd-c3 eth0 192.168.4.2/24
	ip -n sd-c3 route add default via 192.168.4.1
	ip netns exec sd-natC iptables -t nat -A POSTROUTING -o wan -j MASQUERADE
	ip netns exec sd-natC iptables -A FORWARD -i wan -o lan -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
	ip netns exec sd-natC iptables -A FORWARD -i wan -o lan -j DROP
	ip netns exec sd-natC iptables -A INPUT -i wan -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
	ip netns exec sd-natC iptables -A INPUT -i wan -j DROP
	link sd-host eth1 192.168.3.1/24 sd-lan eth0 192.168.3.50/24
	# A web server "on the internet" that is not the rendezvous server
	# (whose address stays off an exit route).
	ip -n sd-inet addr add 100.64.0.9/24 dev br0
}

ns_of() { case $1 in alpha) echo sd-host ;; bravo) echo sd-cli ;; charlie) echo sd-c3 ;; esac; }
# Each device gets its own hosts file, /etc/netns/NS/hosts (which `ip netns
# exec` also mounts over /etc/hosts there), so net-dns hosts never writes the
# machine's /etc/hosts. net-dns auto (the default, alpha and bravo) must leave
# systemd-resolved alone from inside a namespace: see root_snapshot.
dev() { local d=$1 ns; shift; ns=$(ns_of "$d"); ip netns exec "$ns" env REMOHOP_CONFIG_DIR="$LAB/cfg-$d" REMOHOP_SIGNAL=$SIGNAL REMOHOP_HOSTS_FILE="/etc/netns/$ns/hosts" "$@"; }
dremohop() { local d=$1; shift; dev "$d" "$REMOHOP" "$@"; }

# icmp_ping DEVICE NAME: resolve NAME there and ping it (raw ICMP) once a
# second, as ping does, until a reply comes or 10 s have passed. The first
# packet to a peer waits for the link, which takes a rendezvous and a punch.
icmp_ping() {
	dev "$1" python3 -c "
import socket,struct,os,sys,time
a=socket.gethostbyname(sys.argv[1])
s=socket.socket(socket.AF_INET,socket.SOCK_RAW,socket.IPPROTO_ICMP); s.settimeout(1)
start=time.time(); seq=0
while time.time()-start<float(sys.argv[2]):
  seq+=1
  p=struct.pack('!BBHHH',8,0,0,os.getpid()&0xffff,seq)+b'x'*32
  c=sum(struct.unpack('!%dH'%(len(p)//2),p)); c=(c>>16)+(c&0xffff); c=~(c+(c>>16))&0xffff
  s.sendto(p[:2]+struct.pack('!H',c)+p[4:],(a,0))
  try:
    while True:
      d,r=s.recvfrom(200)
      if r[0]==a and d[20]==0: print(a, 'seq', seq, 'after %.1fs'%(time.time()-start)); sys.exit(0)
  except socket.timeout: pass
sys.exit(1)" "$2" "${3:-10}"
}

net_json() { dremohop "$1" net status --json | python3 -c "import json,sys; print(json.load(sys.stdin).get('$2',''))"; }

wait_net() { # device: wait until its mesh is up
	local i
	for i in $(seq 1 75); do [ "$(net_json "$1" up 2>/dev/null)" = True ] && return 0; sleep 0.2; done
	return 1
}

login_code() { # device: ask for a login code and read it from the server's log
	dremohop "$1" login lab@example.com --send-only >/dev/null
	sleep 0.3
	grep -o 'code="[0-9 ]*"' "$LAB/signal.log" | tail -1 | tr -dc 0-9
}

test_mesh() {
	say "remohop net: three devices of one account behind three NATs"
	mesh_lab_up
	stop_all
	rm -rf "${LAB:?}"/cfg-* "${LAB:?}"/host-*.log
	mkdir -p "$LAB/cfg-signal"
	ip netns exec sd-inet env REMOHOP_CONFIG_DIR="$LAB/cfg-signal" "$REMOHOP" signal --listen $SIGNAL --data "$LAB/cfg-signal" \
		--accounts --accounts-dev-codes --dev-codes-on-public-address --account-domains example.com >"$LAB/signal.log" 2>&1 </dev/null &
	sleep 1
	local d i code fp afp out A B C
	declare -A HOSTPID
	for d in alpha bravo charlie; do
		mkdir -p "$LAB/cfg-$d" "/etc/netns/$(ns_of $d)"
		printf '127.0.0.1\tlocalhost\n' >"/etc/netns/$(ns_of $d)/hosts"
		dremohop $d config set name $d
		dev $d "$REMOHOP" -v host --signal $SIGNAL >"$LAB/host-$d.log" 2>&1 </dev/null &
		HOSTPID[$d]=$!
	done
	for d in alpha bravo charlie; do
		for i in $(seq 1 100); do grep -q 'ID:' "$LAB/host-$d.log" 2>/dev/null && break; sleep 0.2; done
		grep -q 'ID:' "$LAB/host-$d.log" || { fail "host $d did not register"; tail -5 "$LAB/host-$d.log"; return; }
	done
	ok "three hosts registered"

	# One account: alpha creates it, bravo and charlie join, alpha approves.
	code=$(login_code alpha)
	afp=$(dremohop alpha login lab@example.com --code "$code" --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["account"])')
	for d in bravo charlie; do
		code=$(login_code $d)
		fp=$(dremohop $d login lab@example.com --code "$code" --account-fingerprint "$afp" --no-wait --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["device"])')
		dremohop alpha account approve "$fp" >/dev/null
		dremohop $d account sync >/dev/null 2>&1 || true
	done
	dremohop bravo account sync >/dev/null 2>&1 || true
	if dremohop charlie account --json | grep -q '"bravo"'; then ok "one account with alpha, bravo and charlie"; else fail "account setup"; dremohop charlie account 2>&1 | head; return; fi

	# As in the VPN test: built-in chains exist once iptables has been used.
	for t in filter nat; do ip netns exec sd-host iptables -t $t -L -n >/dev/null; ip netns exec sd-host iptables -t $t -N natlab-x; ip netns exec sd-host iptables -t $t -X natlab-x; done
	ip netns exec sd-host iptables -A FORWARD -j ACCEPT; ip netns exec sd-host iptables -D FORWARD -j ACCEPT
	ip netns exec sd-host iptables -t nat -A POSTROUTING -j ACCEPT; ip netns exec sd-host iptables -t nat -D POSTROUTING -j ACCEPT
	for d in alpha bravo charlie; do snapshot "$(ns_of $d)" >"$LAB/$d.before"; done
	dremohop alpha net up >"$LAB/up-alpha.txt" 2>&1 || true
	dremohop bravo net up >"$LAB/up-bravo.txt" 2>&1 || true
	dremohop charlie net up --dns hosts >"$LAB/up-charlie.txt" 2>&1 || true
	for d in alpha bravo charlie; do
		if wait_net $d; then ok "$d: net up as $(net_json $d fqdn) $(net_json $d addr4)"; else fail "$d: net up"; cat "$LAB/up-$d.txt"; dremohop $d net status; return; fi
	done
	if pgrep -x systemd-resolve >/dev/null && command -v resolvectl >/dev/null; then
		if dremohop alpha net status | grep -q 'systemd-resolved left alone'; then ok "net-dns auto in a namespace: systemd-resolved (root namespace) left alone, and says so"; else fail "net-dns auto touched or did not report systemd-resolved"; dremohop alpha net status | sed 's/^/         /'; fi
	else
		echo "   skip  net-dns auto next to systemd-resolved (not running here; root_same still checks the rest)"
	fi
	for i in $(seq 1 50); do grep -q 'charlie.remohop' /etc/netns/sd-c3/hosts && grep -q 'alpha.remohop' /etc/netns/sd-c3/hosts && break; sleep 0.1; done
	if grep -q "^$(net_json alpha addr4)[[:space:]]alpha.remohop" /etc/netns/sd-c3/hosts; then ok "net-dns hosts: charlie's own hosts file has the mesh names"; else fail "net-dns hosts block"; sed 's/^/         /' /etc/netns/sd-c3/hosts; fi
	if dremohop bravo net peers | grep -q ' up '; then fail "links exist before any traffic"; else ok "no links before traffic (they come up on demand)"; fi
	A=$(net_json alpha addr4); B=$(net_json bravo addr4); C=$(net_json charlie addr4)
	case "$A $B $C" in "10.78."*" 10.78."*" 10.78."*) ok "addresses from 10.78.0.0/16: $A $B $C" ;; *) fail "addresses $A $B $C" ;; esac
	# Each device resolves through its own mesh responder.
	for d in alpha bravo charlie; do
		mkdir -p "/etc/netns/$(ns_of $d)"
		echo "nameserver $(net_json $d addr4)" >"/etc/netns/$(ns_of $d)/resolv.conf"
	done
	check "bravo pings charlie.remohop (bravo and charlie behind different NATs)" icmp_ping bravo charlie.remohop
	sed 's/^/         /' "$LAB/out.txt"
	check "charlie pings alpha.remohop" icmp_ping charlie alpha.remohop
	sed 's/^/         /' "$LAB/out.txt"
	check "alpha pings bravo.remohop" icmp_ping alpha bravo.remohop
	sed 's/^/         /' "$LAB/out.txt"
	if dremohop bravo net peers | grep -q 'charlie.remohop.*yes *up *punched'; then ok "remohop net peers: link to charlie up over a punched path"; else fail "net peers"; dremohop bravo net peers | sed 's/^/         /'; fi
	# A path through the mesh itself (a peer's mesh address, reached over an
	# existing link) must never be offered, probed or answered: a link set up
	# over it dies with the link it rides on (TX climbing, RX 0).
	local M6; M6=$(net_json alpha prefix6); M6=${M6%%::*}; M6=${M6:-fdff:none}
	if grep -h 'msg=introduced' "$LAB"/host-*.log | grep -qE "host_candidates=\"[^\"]*(10\\.78\\.|\\[?$M6:)"; then
		fail "a device offered its mesh address as a candidate"; grep -h 'msg=introduced' "$LAB"/host-*.log | grep -o 'host_candidates="[^"]*"' | sort -u | head -5 | sed 's/^/         /'
	else ok "no device offers its mesh address as a candidate"; fi
	if grep -hE "punch: path answered.* remote=\\[?(10\\.78\\.|$M6:)|session opened.* from=\\[?(10\\.78\\.|$M6:)" "$LAB"/host-*.log >"$LAB/out.txt"; then
		fail "a punched path or session through the mesh itself"; head -5 "$LAB/out.txt" | sed 's/^/         /'
	else ok "no punched path or session runs through the mesh itself"; fi
	if grep -q 'client=net:' "$LAB/host-bravo.log" "$LAB/host-charlie.log" "$LAB/host-alpha.log"; then ok "the links' logins are limited to the mesh (net:NAME)"; else fail "scoped login"; grep 'session opened' "$LAB"/host-*.log | tail -3; fi
	code=0; dremohop bravo "$(grep -m1 'ID:' "$LAB/host-charlie.log" | tr -dc 0-9)" shell -c true >"$LAB/out.txt" 2>&1 || code=$?
	if [ "$code" != 0 ]; then ok "a mesh device still cannot open a shell on another (account-trust off)"; else fail "mesh member got a shell"; fi

	# A policy set on alpha reaches charlie, which enforces it.
	mkdir -p "$LAB/www-c"; echo mesh-web >"$LAB/www-c/index.html"
	dev charlie python3 -m http.server 8080 --bind "$C" --directory "$LAB/www-c" >/dev/null 2>&1 </dev/null &
	dev charlie python3 -m http.server 8090 --bind "$C" --directory "$LAB/www-c" >/dev/null 2>&1 </dev/null &
	sleep 0.7
	out=$(dev bravo curl -s --max-time 4 http://charlie.remohop:8090/ || true)
	if [ "$out" = mesh-web ]; then ok "before any policy: bravo reaches charlie.remohop:8090"; else fail "8090 before the policy (got '$out')"; fi
	cat >"$LAB/policy.json" <<-EOF
		{"version": 1, "rules": [{"from": ["*"], "to": ["*"], "ports": ["icmp", "8080/tcp", "53"]}]}
	EOF
	check "alpha: remohop net policy set" dremohop alpha net policy set "$LAB/policy.json"
	for i in $(seq 1 75); do [ "$(net_json charlie policy_version)" = 1 ] && break; sleep 0.2; done
	if [ "$(net_json charlie policy_version)" = 1 ]; then ok "charlie adopted alpha's signed policy"; else fail "policy distribution"; dremohop charlie net status; fi
	out=$(dev bravo curl -s --max-time 4 http://charlie.remohop:8080/ || true)
	if [ "$out" = mesh-web ]; then ok "the policy allows bravo -> charlie:8080"; else fail "8080 under the policy (got '$out')"; fi
	code=0; dev bravo curl -s --max-time 3 http://charlie.remohop:8090/ >/dev/null 2>&1 || code=$?
	if [ "$code" = 28 ]; then ok "the policy blocks bravo -> charlie:8090 (timed out)"; else fail "8090 not blocked (curl exit $code)"; fi
	check "ping is still allowed by the policy" icmp_ping bravo charlie.remohop
	check "bravo: remohop net policy reset" dremohop bravo net policy reset
	for i in $(seq 1 75); do [ "$(net_json charlie policy_version)" = 2 ] && break; sleep 0.2; done
	out=$(dev bravo curl -s --max-time 4 http://charlie.remohop:8090/ || true)
	if [ "$out" = mesh-web ]; then ok "after the reset (version 2, from bravo): 8090 open again"; else fail "8090 after reset (got '$out')"; fi

	# charlie's host is killed outright and started again: bravo notices the
	# dead link (keep-alives) and connects anew on the next packet.
	kill -9 "${HOSTPID[charlie]}"; wait "${HOSTPID[charlie]}" 2>/dev/null || true
	for i in $(seq 1 50); do ip -n sd-c3 -o link show | grep -q ' remohop[0-9]' || break; sleep 0.1; done
	dev charlie "$REMOHOP" -v host --signal $SIGNAL >>"$LAB/host-charlie.log" 2>&1 </dev/null &
	if wait_net charlie; then ok "charlie's host restarted with the mesh (net stays on)"; else fail "charlie mesh after restart"; fi
	check "bravo reaches charlie.remohop again after charlie was killed (reconnect)" icmp_ping bravo charlie.remohop 30
	sed 's/^/         /' "$LAB/out.txt"
	dev charlie python3 -m http.server 8080 --bind "$C" --directory "$LAB/www-c" >/dev/null 2>&1 </dev/null &

	# alpha: subnet router for 192.168.3.0/24 and exit node.
	mkdir -p "$LAB/www-lan" "$LAB/www-inet"
	echo from-the-hosts-lan >"$LAB/www-lan/index.html"; echo from-the-internet >"$LAB/www-inet/index.html"
	ip netns exec sd-lan python3 -m http.server 8080 --bind 192.168.3.50 --directory "$LAB/www-lan" >"$LAB/lan-http.log" 2>&1 </dev/null &
	ip netns exec sd-inet python3 -m http.server 8081 --bind 100.64.0.9 --directory "$LAB/www-inet" >"$LAB/inet-http.log" 2>&1 </dev/null &
	sleep 0.7
	if dev bravo curl -s --max-time 2 http://192.168.3.50:8080/ >/dev/null 2>&1; then fail "alpha's LAN reachable without routes (lab broken)"; fi
	check "alpha: net up --route 192.168.3.0/24 --exit" dremohop alpha net up --route 192.168.3.0/24 --exit
	check "bravo: net up --accept-routes" dremohop bravo net up --accept-routes
	check "charlie: net up --use-exit alpha" dremohop charlie net up --use-exit alpha
	for i in $(seq 1 75); do dremohop bravo net status | grep -q '192.168.3.0/24 via alpha' && break; sleep 0.2; done
	out=$(dev bravo curl -s --max-time 5 http://192.168.3.50:8080/ || true)
	if [ "$out" = from-the-hosts-lan ]; then ok "bravo reaches 192.168.3.50 on alpha's LAN through the mesh"; else fail "subnet route (got '$out')"; dremohop bravo net status | sed 's/^/         /'; fi
	if grep -q '^192.168.3.1 ' "$LAB/lan-http.log"; then ok "the LAN machine sees alpha's address (masquerade)"; else fail "masquerade"; cat "$LAB/lan-http.log"; fi
	for i in $(seq 1 75); do [ "$(net_json charlie exit_active)" = True ] && break; sleep 0.2; done
	out=$(dev charlie curl -s --max-time 5 http://100.64.0.9:8081/ || true)
	if [ "$out" = from-the-internet ] && grep -q '^100.65.1.2 ' "$LAB/inet-http.log"; then ok "charlie's internet traffic leaves through alpha (seen from alpha's NAT, 100.65.1.2)"; else fail "exit node (got '$out')"; cat "$LAB/inet-http.log"; dremohop charlie net status | sed 's/^/         /'; fi
	check "charlie still pings bravo.remohop with the exit route on" icmp_ping charlie bravo.remohop

	for d in alpha bravo charlie; do check "$d: net down" dremohop $d net down; done
	sleep 0.5
	if ! grep -q 'remohop' /etc/netns/sd-c3/hosts; then ok "net-dns hosts: net down removed the block"; else fail "hosts block left after net down"; sed 's/^/         /' /etc/netns/sd-c3/hosts; fi
	for d in alpha bravo charlie; do same "$d: interfaces, routes, firewall and forwarding exactly as before" "$LAB/$d.before" "$(ns_of $d)"; done
}

# samelan_up: host and client on one LAN behind one cone NAT (a bridge on
# the router), the server on the internet segment behind one provider hop.
samelan_up() {
	teardown
	local n
	for n in "${NS[@]}"; do ip netns add "$n"; ip -n "$n" link set lo up; done
	ip -n sd-inet link add br0 type bridge
	ip -n sd-inet addr add 100.64.0.1/24 dev br0
	ip -n sd-inet link set br0 up
	for n in sd-ispA sd-natA; do ip netns exec $n sysctl -qw net.ipv4.ip_forward=1; done
	link sd-ispA upl 100.64.0.2/24 sd-inet pA; ip -n sd-inet link set pA master br0
	link sd-natA wan 100.65.1.2/24 sd-ispA dwn 100.65.1.1/24
	ip -n sd-natA route add default via 100.65.1.1
	ip -n sd-inet route add 100.65.1.0/24 via 100.64.0.2
	ip -n sd-natA link add brlan type bridge
	ip -n sd-natA addr add 192.168.1.1/24 dev brlan
	ip -n sd-natA link set brlan up
	link sd-host eth0 192.168.1.2/24 sd-natA lh; ip -n sd-natA link set lh master brlan
	link sd-cli eth0 192.168.1.3/24 sd-natA lc; ip -n sd-natA link set lc master brlan
	ip -n sd-host route add default via 192.168.1.1
	ip -n sd-cli route add default via 192.168.1.1
	ip netns exec sd-natA iptables -t nat -A POSTROUTING -o wan -j MASQUERADE
	ip netns exec sd-natA iptables -A FORWARD -i wan -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
	ip netns exec sd-natA iptables -A FORWARD -i wan -j DROP
	ip netns exec sd-natA iptables -A INPUT -i wan -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
	ip netns exec sd-natA iptables -A INPUT -i wan -j DROP
}

# timed_ping: one ping to the host; sets T (milliseconds) and leaves the
# output in $LAB/tping.txt; returns the ping's exit code.
timed_ping() {
	local t0 code=0
	t0=$(date +%s%N)
	remohop_pass "$ID" ping -c 1 >"$LAB/tping.txt" 2>&1 || code=$?
	T=$((($(date +%s%N) - t0) / 1000000))
	return $code
}

test_samelan() {
	say "host and client behind one router"
	samelan_up
	RELAY=1 start_services
	if timed_ping && grep -q 'lan path' "$LAB/tping.txt"; then ok "same LAN: lan path (${T} ms)"; else fail "same LAN (${T} ms)"; cat "$LAB/tping.txt"; fi

	say "the same, with client isolation (a guest network) and no hairpin: the relay, quickly"
	ip netns exec sd-natA bridge link set dev lh isolated on
	ip netns exec sd-natA bridge link set dev lc isolated on
	if cli ping -c 1 -W 1 192.168.1.2 >/dev/null 2>&1; then fail "isolation not in effect (lab broken)"; fi
	rm -f "$LAB/cfg-cli/relay-hints.json"
	if timed_ping && grep -q 'relayed path' "$LAB/tping.txt" && [ "$T" -le 5000 ]; then
		ok "isolated: relayed after ${T} ms (was 12 s: punch, retry, then relay)"
	else
		fail "isolated: expected a relayed session within 5 s (${T} ms)"; cat "$LAB/tping.txt"
	fi
}

test_mtu() {
	say "the client's uplink carries no IPv4 packet over 1300 bytes"
	lab_up cone; start_services
	local W=$LAB/work
	# silently, as a tunnel whose ICMP is filtered does
	ip netns exec sd-ispB iptables -A FORWARD -p udp -m length --length 1301:65535 -j DROP
	if timed_ping && grep -q 'punched path' "$LAB/tping.txt"; then ok "ping through a silent 1300-byte limit (${T} ms)"; else fail "ping through a silent 1300-byte limit (${T} ms)"; cat "$LAB/tping.txt"; fi
	ip netns exec sd-ispB iptables -F FORWARD
	# and as a link MTU on the client's own LAN (the client's sends of more
	# fail locally; everyone else meets it mid-path)
	ip -n sd-cli link set eth0 mtu 1300; ip -n sd-natB link set lan mtu 1300
	if timed_ping; then ok "ping over a 1300-byte LAN (${T} ms)"; else fail "ping over a 1300-byte LAN (${T} ms)"; cat "$LAB/tping.txt"; fi
	head -c 3000000 /dev/urandom >"$W/mtu.bin"
	check "cp upload over a 1300-byte LAN" remohop_pass "$ID" cp "$W/mtu.bin" ":$W/remote/mtu.bin"
	check "cp download over a 1300-byte LAN" remohop_pass "$ID" cp ":$W/remote/mtu.bin" "$W/mtu.back"
	if cmp -s "$W/mtu.bin" "$W/mtu.back" && cmp -s "$W/mtu.bin" "$W/remote/mtu.bin"; then ok "3 MB round trip is byte-identical"; else fail "cp integrity over a small MTU"; fi
}

test_rebind() {
	say "the host's router gets a new public address under a registered host"
	lab_up cone; start_services
	if timed_ping && grep -q 'punched path' "$LAB/tping.txt"; then ok "before: punched path"; else fail "before"; cat "$LAB/tping.txt"; fi
	ip -n sd-natA addr del 100.65.1.2/24 dev wan
	ip -n sd-natA addr add 100.65.1.3/24 dev wan
	ip -n sd-natA route replace default via 100.65.1.1
	local i t0=$SECONDS
	for i in $(seq 1 60); do
		grep -q 'registered with the rendezvous server.*public_addr=100.65.1.3' "$LAB/host.log" && break
		sleep 0.5
	done
	if grep -q 'registered with the rendezvous server.*public_addr=100.65.1.3' "$LAB/host.log"; then
		ok "the host registered again at its new address after $((SECONDS - t0)) s"
	else
		fail "the host never registered at its new address"; grep -E 'registered|rendezvous' "$LAB/host.log" | tail -5 | sed 's/^/         /'
	fi
	if timed_ping && grep -q 'punched path' "$LAB/tping.txt"; then ok "after: punched path to the new address (${T} ms)"; else fail "after the address change (${T} ms)"; cat "$LAB/tping.txt"; fi
}

test_routeloss() {
	say "the client's default route disappears for a second during a session"
	lab_up cone; start_services
	(
		code=0
		remohop_pass "$ID" shell -c 'for i in $(seq 80); do echo $i; sleep 0.1; done' >"$LAB/rl.out" 2>&1 || code=$?
		echo "exit=$code" >>"$LAB/rl.out"
	) &
	local sh=$!
	sleep 2
	ip -n sd-cli route del default
	sleep 1
	ip -n sd-cli route add default via 192.168.2.1
	wait $sh || true
	local lines; lines=$(grep -c '^[0-9]' "$LAB/rl.out" || true)
	if [ "$lines" = 80 ] && grep -q '^exit=0' "$LAB/rl.out"; then
		ok "the session survived: 80 of 80 lines, exit 0"
	else
		fail "the session did not survive the route loss ($lines of 80 lines)"; tail -3 "$LAB/rl.out" | sed 's/^/         /'
	fi
}

# ---- relay nodes ---------------------------------------------------------
# Relay nodes sit on the internet segment, one hop from both providers'
# routers, as the rendezvous server does:
#
#   sd-nodeA 100.64.0.4 --+-- sd-inet br0 (100.64.0.1)
#   sd-nodeB 100.64.0.5 --+
#
# far_server MS: the rendezvous server's own packets leave MS later (tc
# netem on its bridge device, which only what the server itself sends
# passes; what the bridge forwards between the others is not delayed), so
# the server is far from everyone while peers and nodes are near each
# other. Fails where the kernel has no netem.
far_server() {
	command -v tc >/dev/null || return 1
	ip netns exec sd-inet tc qdisc add dev br0 root netem delay "${1}ms" 2>/dev/null
}

node_up() { # NS ADDR: a relay node's namespace on the internet segment
	local port=n${1#sd-node}
	link "$1" upl "$2/24" sd-inet "$port"
	ip -n sd-inet link set "$port" master br0
	ip -n "$1" route add 100.65.1.0/24 via 100.64.0.2
	ip -n "$1" route add 100.65.2.0/24 via 100.64.0.3
}

# no_keys: log lines as CI may print them (its logs are public): without
# anything that looks like a key.
no_keys() { sed -E 's/[A-Za-z0-9+/_-]{40,}=*/(key hidden)/g'; }

# start_node NS: runs a relay node of the lab's server in NS, with its key
# in $LAB/NS (listed in $LAB/relay-nodes under the name NS without "sd-"),
# and waits until the server has it up.
start_node() {
	local pin i name=${1#sd-}
	pin=$(ip netns exec sd-inet "$REMOHOP" signal --show-key --data "$LAB/cfg-signal" | sed -n 's/^server key: //p')
	# In a subshell of its own, so that killing it later is not reported.
	(ip netns exec "$1" env REMOHOP_CONFIG_DIR="$LAB/$1" "$REMOHOP" signal --relay-node --upstream $SIGNAL --upstream-pin "$pin" \
		--data "$LAB/$1" >"$LAB/$1.log" 2>&1 </dev/null &)
	for i in $(seq 1 50); do
		grep -q "relay node up.*node=$name" "$LAB/signal.log" && return 0
		sleep 0.2
	done
	echo "   relay node $name did not come up:"
	grep 'level=' "$LAB/$1.log" | no_keys | tail -3 | sed 's/^/         /'
	return 1
}
start_nodes() { local n; for n in $NODES; do start_node "$n" || return 1; done; }

# relayed_bytes: what the server counted as relayed since it started (its
# panel's API, on loopback inside sd-inet).
relayed_bytes() {
	ip netns exec sd-inet curl -s --max-time 3 http://127.0.0.1:8810/api/relay |
		python3 -c 'import json, sys; print(json.load(sys.stdin)["bytes"]["total"])' 2>/dev/null || echo 0
}

test_relaynode() {
	say "relay nodes: a node near both peers, the rendezvous server far from them"
	lab_up symmetric
	node_up sd-nodeA 100.64.0.4
	node_up sd-nodeB 100.64.0.5
	local far="" only=--relay-nodes-only n
	if far_server 40; then
		far=1 only=
		NODES=sd-nodeA
		ok "the server's packets are delayed by 40 ms (tc netem), the node's are not"
	else
		NODES="sd-nodeA sd-nodeB"
		echo "   note  no tc netem here: the server relays through two nodes only (--relay-nodes-only); the choice"
		echo "         of the nearest relay and the move to the server's own relay are not checked"
	fi
	: >"$LAB/relay-nodes"
	for n in $NODES; do
		mkdir -p "$LAB/$n"
		ip netns exec "$n" env REMOHOP_CONFIG_DIR="$LAB/$n" "$REMOHOP" signal --relay-node --show-key --data "$LAB/$n" |
			sed -n "s/^relay node key: \(.*\)/\1  ${n#sd-}/p" >>"$LAB/relay-nodes"
	done
	if [ "$(wc -l <"$LAB/relay-nodes")" != "$(wc -w <<<"$NODES")" ]; then fail "no relay node keys"; return; fi
	# The nodes connect before the host registers, so that the host
	# measures its round trips to them as it registers.
	RELAY=1 SIGNAL_FLAGS="--relay-nodes $LAB/relay-nodes $only --panel 127.0.0.1:8810" BEFORE_HOST=start_nodes start_services
	ok "relay nodes up: $(sed -nE 's/.*relay node up.* node=([A-Za-z]+).*/\1/p' "$LAB/signal.log" | tr '\n' ' ')"

	local code=0 via
	remohop_pass "$ID" ping -c 3 >"$LAB/rn.txt" 2>&1 || code=$?
	via=$(sed -nE 's/^PING .* over relayed path .* -> (100\.64\.0\.[45]):[0-9]+ .*/\1/p' "$LAB/rn.txt")
	if [ "$code" = 0 ] && [ -n "$via" ]; then
		ok "relayed through the node at $via, and the ping says so"
	else
		fail "a ping relayed through a node (exit $code)"; sed 's/^/         /' "$LAB/rn.txt" | head -8
	fi
	if grep -q 'relay session started.* node=node' "$LAB/signal.log"; then
		ok "the server logged the session as on the node"
	else
		fail "no relay session on a node in the server's log"; grep 'relay session' "$LAB/signal.log" | no_keys | tail -3 | sed 's/^/         /'
	fi
	if [ -n "$far" ]; then
		local worst
		worst=$(sed -nE 's/^reply from .* time=([0-9]+)\..*/\1/p' "$LAB/rn.txt" | sort -n | tail -1)
		if [ -n "$worst" ] && [ "$worst" -lt 40 ]; then
			ok "round trips through the node: at most ${worst} ms (through the server they would take 80 ms or more)"
		else
			fail "round trip through the node: ${worst:-no reply} ms"
		fi
	fi

	local W=$LAB/work before after i
	before=$(relayed_bytes)
	head -c 2000000 /dev/urandom >"$W/rn.bin"
	check "cp upload through the node" remohop_pass "$ID" cp "$W/rn.bin" ":$W/remote/rn.bin"
	check "cp download through the node" remohop_pass "$ID" cp ":$W/remote/rn.bin" "$W/rn.back"
	if cmp -s "$W/rn.bin" "$W/rn.back" && cmp -s "$W/rn.bin" "$W/remote/rn.bin"; then ok "2 MB round trip through the node is byte-identical"; else fail "cp integrity through the node"; fi
	# A node reports its sessions' bytes every 5 seconds.
	after=$before
	for i in $(seq 1 30); do
		after=$(relayed_bytes)
		[ "$after" -lt $((before + 4000000)) ] || break
		sleep 0.5
	done
	if [ "$after" -ge $((before + 4000000)) ]; then
		ok "the server counted what the node relayed ($(((after - before) / 1000)) kB)"
	else
		fail "the server counted $((after - before)) bytes of the 4 MB the node relayed"
	fi

	# The node under a running session is killed: the session moves on.
	(
		code=0
		cli env REMOHOP_PASSWORD=$PASSWORD timeout 90 "$REMOHOP" "$ID" shell -c 'for i in $(seq 200); do echo $i; sleep 0.1; done' \
			>"$LAB/rnk.out" 2>"$LAB/rnk.err" || code=$?
		echo "exit=$code" >>"$LAB/rnk.out"
	) &
	local sh=$!
	for i in $(seq 1 50); do
		[ "$(grep -c '^[0-9]' "$LAB/rnk.out" 2>/dev/null || true)" -lt 20 ] || break
		sleep 0.2
	done
	via=$(grep -oE 'relay node of the rendezvous server \(100\.64\.0\.[45]\)' "$LAB/rnk.err" | grep -oE '100\.64\.0\.[45]' | tail -1 || true)
	if [ -z "$via" ]; then
		fail "the session did not start on a node"; no_keys <"$LAB/rnk.err" | tail -5 | sed 's/^/         /'
		wait $sh || true
		return
	fi
	n=sd-nodeA; [ "$via" = 100.64.0.4 ] || n=sd-nodeB
	ip netns pids "$n" | xargs -r kill -9 2>/dev/null || true
	wait $sh || true
	local lines; lines=$(grep -c '^[0-9]' "$LAB/rnk.out" || true)
	if [ "$lines" = 200 ] && grep -q '^exit=0' "$LAB/rnk.out"; then
		ok "the session survived the loss of its node ($via): 200 of 200 lines"
	else
		fail "the session did not survive the loss of its node ($lines of 200 lines)"; no_keys <"$LAB/rnk.err" | grep -v '^$' | tail -5 | sed 's/^/         /'
	fi
	local want="the rendezvous server's relay"
	[ -n "$far" ] || want="a relay node of the rendezvous server"
	if grep -q "session continues through $want" "$LAB/rnk.err" && ! grep -q "session continues through .*($via)" "$LAB/rnk.err"; then
		ok "and moved to $want"
	else
		fail "the session did not move to $want"; grep 'session continues' "$LAB/rnk.err" | tail -2 | sed 's/^/         /'
	fi
}

# ---- hard networks -------------------------------------------------------
# The network classes where a session is hardest to get, as a matrix: what
# a first dial ends up on (punched, relayed, the websocket bridge, nothing)
# and how long it takes. docs/traversal.md has the table and what each
# class is in the real world.
RUNS=${NATLAB_RUNS:-3}
RUNS_SET=${NATLAB_RUNS:+1}   # asked for: gaps are then dialled as often as the rest
MATRIX=$LAB/matrix.tsv
PKI=$LAB/pki       # the CA of the lab's "public" web, and signal.lab's certificate
CORP=$LAB/corp     # the CA of the TLS-inspecting proxy
WSS=wss://signal.lab/remohop/v1/udp

# hard_up MODE: lab_up, and names: the rendezvous server is signal.lab and
# the client network's proxy and portal have names too. Nothing answers
# DNS, so a name is in the hosts file or unknown at once.
hard_up() {
	lab_up "$1"
	local n
	for n in sd-cli sd-host sd-natA sd-natB sd-inet; do
		mkdir -p "/etc/netns/$n"
		printf '127.0.0.1\tlocalhost\n100.64.0.1\tsignal.lab bridge.lab\n192.168.2.1\tproxy.lab portal.lab\n' >"/etc/netns/$n/hosts"
		echo 'nameserver 127.0.0.1' >"/etc/netns/$n/resolv.conf"
	done
	PROXY_PID=
}

# cgnat: the provider routers translate as well (carrier-grade NAT), so
# each side sits behind two NATs and its router's WAN address is private.
cgnat() {
	local r
	for r in sd-ispA sd-ispB; do
		ip netns exec $r iptables -t nat -A POSTROUTING -o upl -j MASQUERADE
		ip netns exec $r iptables -A FORWARD -i upl -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
		ip netns exec $r iptables -A FORWARD -i upl -j DROP
		# The two carrier NATs are neighbours here (real ones are many
		# hops apart), so a probe sent with a low TTL to open the sender's
		# own NATs arrives at the other one. A carrier-grade NAT drops
		# what it did not ask for without remembering it.
		ip netns exec $r iptables -A INPUT -i upl -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
		ip netns exec $r iptables -A INPUT -i upl -j DROP
	done
	ip -n sd-inet route del 100.65.1.0/24; ip -n sd-inet route del 100.65.2.0/24
	ip -n sd-ispA route del 100.65.2.0/24; ip -n sd-ispB route del 100.65.1.0/24
}

# far_nat ROUTER: the router behaves like a NAT four or more hops away from
# the machine behind it (an office network's firewall behind its switches
# and core routers, a carrier-grade NAT deep in a provider's network):
# packets sent with a TTL below four never reach it, so they open nothing.
far_nat() {
	ip netns exec "$1" iptables -t mangle -A PREROUTING -i lan -m ttl --ttl-lt 4 -j DROP
}

# hard_section NAME: whether NATLAB_HARD (a comma-separated list of
# sections, default all of them) asks for this section of the matrix.
hard_section() {
	case ",${NATLAB_HARD:-all}," in *,all,* | *,"$1",*) return 0 ;; esac
	return 1
}

# proxy_start ARGS: (re)starts the middlebox on the client network's router.
proxy_start() {
	[ -z "${PROXY_PID:-}" ] || { kill "$PROXY_PID" 2>/dev/null || true; wait "$PROXY_PID" 2>/dev/null || true; }
	ip netns exec sd-natB "$LABPROXY" "$@" >>"$LAB/proxy.log" 2>&1 </dev/null &
	PROXY_PID=$!
	sleep 0.3
}

# measure CLASS WANT [VAR=value...]: RUNS first dials (nothing remembered
# from the one before) with the client's environment extended, one line of
# the matrix, and a verdict. WANT is a regular expression the path must
# match on every dial, or "gap" for a class that is known not to connect:
# listed, not failed. WITHIN, if set, bounds the median time in ms.
measure() {
	local class=$1 want=$2; shift 2
	local i okc=0 bad=0 code ms t0 p path times="" why="" med lo hi runs=$RUNS
	# A class that is known not to connect is dialled once, unless asked.
	[ "$want" != gap ] || [ -n "$RUNS_SET" ] || runs=1
	: >"$LAB/m.paths"
	for i in $(seq 1 "$runs"); do
		rm -f "$LAB/cfg-cli/relay-hints.json" "$LAB/cfg-cli/ws-hints.json"
		t0=$(date +%s%N); code=0
		cli env REMOHOP_PASSWORD=$PASSWORD "$@" timeout 90 "$REMOHOP" "$ID" ping -c 1 >"$LAB/m.txt" 2>&1 || code=$?
		ms=$((($(date +%s%N) - t0) / 1000000))
		times="$times $ms"
		if [ "$code" = 0 ]; then
			okc=$((okc + 1))
			p=$(sed -nE 's/^PING .* over ([a-z]+ path( \(websocket\))?) .*/\1/p' "$LAB/m.txt" | head -1)
			echo "$p" >>"$LAB/m.paths"
			[ "$want" = gap ] || echo "$p" | grep -qE "^($want)\$" || bad=$((bad + 1))
		else
			why=$(grep -v '^$' "$LAB/m.txt" | tail -1 | cut -c1-160)
			cp "$LAB/m.txt" "$LAB/m.failed.txt"
		fi
	done
	times=$(echo $times | tr ' ' '\n' | sort -n)
	med=$(echo "$times" | sed -n "$(((runs + 1) / 2))p"); lo=$(echo "$times" | head -1); hi=$(echo "$times" | tail -1)
	# every path a dial took, most frequent first
	path=$(sort "$LAB/m.paths" | uniq -c | sort -rn | awk '{ $1 = ""; sub(/^ /, ""); printf "%s%s", sep, $0; sep = ", " }')
	[ "$okc" -gt 0 ] || path="no connection"
	printf '%s\t%s/%s\t%s\t%s\t%s\t%s\n' "$class" "$okc" "$runs" "$path" "$med" "$lo" "$hi" >>"$MATRIX"
	if [ "$want" = gap ]; then
		if [ "$okc" = 0 ]; then printf '   gap   %s: no connection, known (%s ms: %s)\n' "$class" "$med" "$why"
		else printf '   note  %s: listed as a gap, but %s of %s dials connected (%s, %s ms)\n' "$class" "$okc" "$runs" "$path" "$med"; fi
	elif [ "$okc" = "$runs" ] && [ "$bad" = 0 ] && [ "$med" -le "${WITHIN:-90000}" ]; then
		ok "$class: $path, $med ms ($lo to $hi)"
	else
		fail "$class: $okc of $runs dials connected ($path, $med ms, $lo to $hi; wanted $want${WITHIN:+ within $WITHIN ms})"
		sed 's/^/         /' "$([ -s "$LAB/m.failed.txt" ] && echo "$LAB/m.failed.txt" || echo "$LAB/m.txt")" | tail -4
	fi
	rm -f "$LAB/m.failed.txt"
}

# session_through CLASS WANT EVENT...: a 12-second shell session that
# prints a line every 100 ms, with EVENT run three seconds in. The matrix
# gets how many of the 120 lines arrived and the longest silence. WANT is
# the longest silence allowed in ms, or "gap".
session_through() {
	local class=$1 want=$2; shift 2
	rm -f "$LAB/cfg-cli/relay-hints.json" "$LAB/cfg-cli/ws-hints.json"
	(
		cli env REMOHOP_PASSWORD=$PASSWORD timeout 90 "$REMOHOP" ${NATLAB_VERBOSE:+-v} "$ID" shell -c 'for i in $(seq 120); do echo $i; sleep 0.1; done' 2>"$LAB/sess.err" |
			while read -r l; do echo "$(date +%s%N) $l"; done >"$LAB/sess.out"
	) &
	local sh=$! got gap
	sleep 3
	"$@"
	wait $sh || true
	got=$(grep -cE '^[0-9]+ [0-9]+$' "$LAB/sess.out" || true)
	gap=$(awk 'NR > 1 { g = ($1 - p) / 1e6; if (g > m) m = g } { p = $1 } END { printf "%d", m }' "$LAB/sess.out")
	printf '%s\t%s/120 lines\t%s\t%s\n' "$class" "$got" "$([ "$got" = 120 ] && echo "session survived" || echo "session lost")" "$gap" >>"$MATRIX"
	if [ "$want" = gap ]; then
		if [ "$got" != 120 ]; then printf '   gap   %s: the session was lost, known (%s of 120 lines)\n' "$class" "$got"
		else printf '   note  %s: listed as a gap, but the session survived (longest silence %s ms)\n' "$class" "$gap"; fi
	elif [ "$got" = 120 ] && [ "$gap" -le "$want" ]; then
		ok "$class: the session survived, longest silence $gap ms"
	else
		fail "$class: $got of 120 lines, longest silence $gap ms (wanted at most $want ms)"; tail -3 "$LAB/sess.err" | sed 's/^/         /'
	fi
}

# new_address ROUTER ADDR: the router's public address changes, and with
# it every mapping (the kernel drops the old address's translations).
new_address() {
	local old; old=$(ip -n "$1" -o -4 addr show dev wan | awk '{print $4}')
	ip -n "$1" addr del "$old" dev wan
	ip -n "$1" addr add "$2" dev wan
	ip -n "$1" route replace default via "${2%.*}.1"
}

# cut_direct: the client's router drops UDP between the two networks.
cut_direct() {
	ip netns exec sd-natB iptables -I FORWARD -p udp -d 100.65.1.0/24 -j DROP
	ip netns exec sd-natB iptables -I FORWARD -p udp -s 100.65.1.0/24 -j DROP
}

test_hard() {
	: >"$MATRIX"
	"$LABPROXY" gen "$PKI" signal.lab bridge.lab
	"$LABPROXY" gen "$CORP"
	local wss="--ws-listen 100.64.0.1:443 --ws-tls-cert $PKI/signal.lab.pem --ws-tls-key $PKI/signal.lab-key.pem"
	local trust="SSL_CERT_FILE=$PKI/ca.pem" bridge="REMOHOP_SIGNAL_WS=$WSS" byname="REMOHOP_SIGNAL=signal.lab:21116"
	local proxy="HTTPS_PROXY=http://proxy.lab:3128" cred="HTTPS_PROXY=http://alice:s3cret@proxy.lab:3128"
	local ntcred='HTTPS_PROXY=http://LAB%5Calice:s3cret@proxy.lab:3128'
	local r
	# proxied: cone NATs, a relay and the bridge on TCP 443 with a
	# certificate; nothing leaves the client's network but through
	# whatever proxy_start puts on its router.
	proxied() { hard_up cone; RELAY=1 SIGNAL_FLAGS=$wss start_services; block_udp sd-natB -; }

	if hard_section nat; then
		say "hard networks: NAT combinations"
		hard_up cone; start_services
		measure "cone - cone" 'punched path'
		hard_up cone; far_nat sd-natA; start_services
		WITHIN=1200 measure "cone - cone, the host's NAT four hops out, no relay" 'punched path'
		hard_up cone; far_nat sd-natA; RELAY=1 start_services
		WITHIN=1200 measure "cone - cone, the host's NAT four hops out, relay" 'punched path'
		hard_up cone; cgnat; start_services
		measure "carrier-grade NAT on both sides (two NATs each)" 'punched path'
		NAT_B=symmetric hard_up cone; start_services
		measure "cone host - symmetric client, no relay" gap
		NAT_B=symmetric hard_up cone; RELAY=1 start_services
		measure "cone host - symmetric client, relay" 'relayed path'
		NAT_A=symmetric hard_up cone; start_services
		measure "symmetric host - cone client, no relay" gap
		NAT_A=symmetric hard_up cone; RELAY=1 start_services
		measure "symmetric host - cone client, relay" 'relayed path'
		hard_up symmetric; start_services
		measure "symmetric - symmetric, no relay" gap
		hard_up symmetric; RELAY=1 start_services
		measure "symmetric - symmetric, relay" 'relayed path'
	fi

	if hard_section loss; then
		say "hard networks: a fifth of all packets lost between the NATs and the server"
		hard_up cone
		for r in sd-ispA sd-ispB; do ip netns exec $r iptables -I FORWARD -m statistic --mode random --probability 0.2 -j DROP; done
		RELAY=1 start_services
		measure "cone - cone, 20 % packet loss" 'punched path|relayed path'
	fi

	if hard_section udp; then
		say "hard networks: no UDP out of the client's network"
		hard_up cone; RELAY=1 SIGNAL_FLAGS=$wss start_services
		block_udp sd-natB 100.64.0.1:443
		WITHIN=2500 measure "UDP blocked, only TCP 443 out, bridge configured" 'relayed path \(websocket\)' $bridge $trust
		# Nothing but the server's name is configured: the bridge is found
		# at that name, port 443.
		WITHIN=2500 measure "UDP blocked, only TCP 443 out, server set by name only" 'relayed path \(websocket\)' $byname $trust
		# The server is known by address and says where its bridge is
		# (--ws-url): a client that reached it over UDP once finds the
		# bridge when UDP is blocked later.
		hard_up cone
		RELAY=1 SIGNAL_FLAGS="--ws-listen 100.64.0.1:443 --ws-tls-cert $PKI/bridge.lab.pem --ws-tls-key $PKI/bridge.lab-key.pem --ws-url wss://bridge.lab/remohop/v1/udp" start_services
		check "a dial over UDP, on which the server announces its bridge" cli env REMOHOP_PASSWORD=$PASSWORD $trust "$REMOHOP" "$ID" ping -c 1
		if grep -q 'wss://bridge.lab/remohop/v1/udp' "$LAB/cfg-cli/bridges.json" 2>/dev/null; then ok "the client remembers the announced bridge"; else fail "the announced bridge was not remembered"; fi
		block_udp sd-natB 100.64.0.1:443
		WITHIN=2500 measure "UDP blocked later, server set by address, bridge announced" 'relayed path \(websocket\)' $trust
		# The host's network is the one without UDP, and the host knows
		# the server by name only: it registers through the bridge it
		# finds, and a client on UDP reaches it through the relay.
		hard_up cone
		block_udp sd-natA 100.64.0.1:443
		HOST_SIGNAL=signal.lab:21116 HOST_ENV=$trust RELAY=1 SIGNAL_FLAGS=$wss start_services
		if grep -q 'through its websocket bridge' "$LAB/host.log"; then ok "a host without UDP, set up by name only, registered through the bridge it found"; else fail "host registration through a found bridge"; tail -3 "$LAB/host.log"; fi
		WITHIN=2500 measure "host without UDP (server set by name only), client on UDP" 'relayed path'
	fi

	if hard_section proxy; then
		say "hard networks: only an HTTP proxy gets out (CONNECT to port 443)"
		proxied
		proxy_start connect -listen 192.168.2.1:3128 -ports 443
		measure "HTTP proxy, no authentication" 'relayed path \(websocket\)' $bridge $trust $proxy
		proxy_start connect -listen 192.168.2.1:3128 -ports 443 -auth basic -user alice -pass s3cret
		measure "HTTP proxy, Basic authentication" 'relayed path \(websocket\)' $bridge $trust $cred
		proxy_start connect -listen 192.168.2.1:3128 -ports 443 -auth ntlm -user alice -pass s3cret -domain LAB
		WITHIN=2500 measure "HTTP proxy, NTLM authentication" 'relayed path \(websocket\)' $bridge $trust $ntcred
		if grep -q 'CONNECT signal.lab:443 user=LAB.alice' "$LAB/proxy.log"; then ok "the proxy verified the NTLMv2 response"; else fail "no NTLM-authenticated tunnel in the proxy's log"; tail -3 "$LAB/proxy.log"; fi
		# The same from the proxy setting, for programs that are not started
		# from a shell, and what doctor says while no credentials are set.
		local out
		out=$(cli env $bridge $trust $proxy "$REMOHOP" doctor 2>&1 || true)
		if echo "$out" | grep -q 'HTTP proxy.*proxy.lab:3128 (from the environment' && echo "$out" | grep -q 'asks for authentication before it lets the websocket bridge through'; then
			ok "doctor names the proxy and says that it asks for authentication"
		else fail "doctor on an authenticating proxy"; echo "$out" | grep -iE 'proxy|bridge' | sed 's/^/         /' | head -6; fi
		check "remohop config set proxy" cli "$REMOHOP" config set proxy 'http://LAB%5Calice:s3cret@proxy.lab:3128'
		WITHIN=2500 measure "HTTP proxy, NTLM, from the proxy setting" 'relayed path \(websocket\)' $bridge $trust
		check "remohop config unset proxy" cli "$REMOHOP" config unset proxy
		proxy_start connect -listen 192.168.2.1:3128 -ports 443 -auth negotiate -user alice -pass s3cret -domain LAB
		WITHIN=2500 measure "HTTP proxy, Negotiate authentication (NTLM inside)" 'relayed path \(websocket\)' $bridge $trust $ntcred
		# A wrong password is refused, and said so without repeating it.
		if cli env REMOHOP_PASSWORD=$PASSWORD $bridge $trust 'HTTPS_PROXY=http://LAB%5Calice:wrong-pw@proxy.lab:3128' timeout 60 "$REMOHOP" "$ID" ping -c 1 >"$LAB/m.txt" 2>&1; then
			fail "connected through the proxy with a wrong password"
		elif grep -q 'did not accept' "$LAB/m.txt" && ! grep -q 'wrong-pw' "$LAB/m.txt"; then ok "a wrong proxy password is refused and the error does not repeat it"
		else fail "wrong proxy password: unexpected error"; tail -2 "$LAB/m.txt" | sed 's/^/         /'; fi
		proxy_start connect -listen 192.168.2.1:3128 -ports 443 -auth kerberos -user alice -pass s3cret -domain LAB
		measure "HTTP proxy, Negotiate authentication (Kerberos only)" gap $bridge $trust $ntcred
	fi

	if hard_section tls; then
		say "hard networks: a TLS-inspecting proxy"
		proxied
		proxy_start connect -listen 192.168.2.1:3128 -ports 443 -bump "$CORP" -roots "$PKI/ca.pem"
		measure "TLS inspection, its CA trusted by the machine" 'relayed path \(websocket\)' $bridge "SSL_CERT_FILE=$CORP/ca.pem" $proxy
		if grep -q '^BUMP signal.lab:443$' "$LAB/proxy.log"; then ok "the proxy did inspect the bridge's TLS"; else fail "the bridge's TLS was not inspected (lab broken)"; tail -3 "$LAB/proxy.log"; fi
		measure "TLS inspection, its CA not trusted" gap $bridge $trust $proxy
		proxy_start connect -listen 192.168.2.1:3128 -ports 443 -bump "$CORP" -roots "$PKI/ca.pem" -no-websocket
		measure "TLS inspection that refuses WebSocket" gap $bridge "SSL_CERT_FILE=$CORP/ca.pem" $proxy
	fi

	if hard_section captive; then
		say "hard networks: a captive portal (every connection answered by its login page)"
		proxied
		proxy_start captive -listen 192.168.2.1:8000
		ip netns exec sd-natB "$LABPROXY" captive -listen 192.168.2.1:8443 -tls "$CORP" >>"$LAB/proxy.log" 2>&1 </dev/null &
		ip netns exec sd-natB iptables -t nat -A PREROUTING -i lan -p tcp --dport 443 -j REDIRECT --to-ports 8443
		ip netns exec sd-natB iptables -t nat -A PREROUTING -i lan -p tcp -j REDIRECT --to-ports 8000
		measure "captive portal" gap $bridge $trust
	fi

	# One scenario alone: NATLAB_HARD=rebind-client, rebind-host, rebind-relay,
	# rebind-cut or rebind-relayhost.
	rebind_case() { hard_section rebind || hard_section "rebind-$1"; }
	if rebind_case client || rebind_case host || rebind_case relay || rebind_case cut || rebind_case relayhost; then
		say "hard networks: the path changes under a running session"
	fi
	if rebind_case client; then
		hard_up cone; start_services
		session_through "the client's NAT is rebound, punched session" 8000 new_address sd-natB 100.65.2.3/24
	fi
	if rebind_case host; then
		# The host's own connection to the server has to notice the new
		# address first (its next keep-alive), then it registers again.
		hard_up cone; start_services
		session_through "the host's NAT is rebound, punched session" 16000 new_address sd-natA 100.65.1.3/24
	fi
	if rebind_case relay; then
		hard_up symmetric; RELAY=1 start_services
		session_through "the client's NAT is rebound, relayed session" 8000 new_address sd-natB 100.65.2.3/24
	fi
	if rebind_case cut; then
		# The client's network starts to drop UDP to and from the host's
		# network and nothing else: no direct path any more, the relay
		# is left.
		hard_up cone; RELAY=1 start_services
		session_through "the direct path is cut for good, relay" 12000 cut_direct
	fi
	if rebind_case relayhost; then
		hard_up symmetric; RELAY=1 start_services
		# The host cannot bind again to a relay session it knows nothing
		# more of; the client's repair gets both a new one.
		session_through "the host's NAT is rebound, relayed session" 16000 new_address sd-natA 100.65.1.3/24
	fi

	say "the matrix ($RUNS dials per class; median time from the command's start to its end)"
	awk -F'\t' '{ printf "   %-58s %-12s %-28s %6s ms%s\n", $1, $2, $3, $4, ($5 != "" ? "  (" $5 " to " $6 ")" : "") }' "$MATRIX"
	[ -z "${NATLAB_MATRIX:-}" ] || cp "$MATRIX" "$NATLAB_MATRIX"
}

run() { # mode: the test, its namespaces gone, then the root namespace compared
	"test_$1"
	teardown
	root_same "$1"
}

case "$MODE" in
	cone|symmetric|permissive|relay|relaynode|wsrelay|vpn|mesh|tailnet|samelan|mtu|rebind|routeloss|hard) run "$MODE" ;;
	all) for m in cone symmetric permissive relay relaynode wsrelay tailnet mesh samelan mtu rebind routeloss hard; do run $m; done ;;
	*) echo "usage: $0 [cone|symmetric|permissive|relay|relaynode|wsrelay|vpn|mesh|tailnet|samelan|mtu|rebind|routeloss|hard|all]" >&2; exit 2 ;;
esac

echo
if [ "$FAILED" = 0 ]; then echo "natlab: PASS"; else echo "natlab: FAIL"; exit 1; fi
