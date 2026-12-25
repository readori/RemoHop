package dial

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/nat/vnet"
	"github.com/readori/RemoHop/internal/signal"
)

// Distances for the timing report: one way, between the client's network,
// the host's and the rendezvous server (which also relays). A relay node,
// where a pair has one, is nodeNear from each peer.
var (
	timingClientServer = benchDuration("REMOHOP_BENCH_CS", 20*time.Millisecond)
	timingHostServer   = benchDuration("REMOHOP_BENCH_HS", 30*time.Millisecond)
	timingClientHost   = benchDuration("REMOHOP_BENCH_CH", 25*time.Millisecond)
	// timingLoss is the share of the packets lost on every path between
	// public addresses (REMOHOP_BENCH_LOSS, such as 0.05).
	timingLoss = benchFloat("REMOHOP_BENCH_LOSS", 0)
)

func benchDuration(name string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(name)); err == nil && d >= 0 {
		return d
	}
	return def
}

func benchFloat(name string, def float64) float64 {
	if v, err := strconv.ParseFloat(os.Getenv(name), 64); err == nil && v >= 0 {
		return v
	}
	return def
}

// timingPair is one pair of networks in the timing report.
type timingPair struct {
	name               string
	client, host       vnet.NATKind
	clientNAT, hostNAT func(*vnet.NAT)
	// mapped: the host's router forwards a port to it. sameLAN: both
	// machines are behind the client's NAT. blocked: no UDP gets between
	// the peers, only to the server. noSpares: the client cannot open
	// spare sockets, so it takes no part in hard-NAT punching (as an
	// older peer would not). isolated: the LAN keeps its machines apart
	// (client isolation) and the router does not hairpin.
	mapped, sameLAN, blocked, noSpares, isolated bool
	// node: the server has a relay node near both peers (nodeNear one
	// way to each; see relaynode_test.go).
	node bool
	// clientBurn ports are taken from the client's NAT right before the
	// punch, hostBurn from the host's after it measured it: other traffic
	// behind them.
	clientBurn, hostBurn int
}

func timingPairs() []timingPair {
	seq := func(b *vnet.NAT) {}
	step2 := func(b *vnet.NAT) { b.SetPortStep(2) }
	random := func(b *vnet.NAT) { b.SetRandomPorts(true); b.SeedPorts(7) }
	return []timingPair{
		{name: "full cone / full cone", client: vnet.FullCone, host: vnet.FullCone},
		{name: "full cone / port-restricted", client: vnet.FullCone, host: vnet.PortRestrictedCone},
		{name: "port-restricted / sequential symmetric", client: vnet.PortRestrictedCone, host: vnet.Symmetric, hostNAT: seq},
		{name: "random symmetric / port-restricted", client: vnet.Symmetric, host: vnet.PortRestrictedCone, clientNAT: random},
		{name: "port-restricted / random symmetric", client: vnet.PortRestrictedCone, host: vnet.Symmetric, hostNAT: random},
		{name: "random symmetric (no hard-NAT) / port-restricted", client: vnet.Symmetric, host: vnet.PortRestrictedCone, clientNAT: random, noSpares: true},
		{name: "symmetric / symmetric", client: vnet.Symmetric, host: vnet.Symmetric},
		{name: "symmetric +2 / symmetric +1", client: vnet.Symmetric, host: vnet.Symmetric, clientNAT: step2},
		{name: "symmetric / symmetric, other traffic on both", client: vnet.Symmetric, host: vnet.Symmetric, clientBurn: 3, hostBurn: 5},
		{name: "symmetric (no joint) / symmetric", client: vnet.Symmetric, host: vnet.Symmetric, noSpares: true},
		{name: "random symmetric / symmetric", client: vnet.Symmetric, host: vnet.Symmetric, clientNAT: random},
		{name: "symmetric / random symmetric", client: vnet.Symmetric, host: vnet.Symmetric, hostNAT: random},
		{name: "symmetric / host with port mapping", client: vnet.Symmetric, host: vnet.Symmetric, hostNAT: random, mapped: true},
		{name: "same LAN", client: vnet.PortRestrictedCone, sameLAN: true},
		{name: "same LAN, machines kept apart", client: vnet.PortRestrictedCone, sameLAN: true, isolated: true},
		{name: "port-restricted pair, UDP between them blocked", client: vnet.PortRestrictedCone, host: vnet.PortRestrictedCone, blocked: true},
		{name: "random symmetric / random symmetric", client: vnet.Symmetric, host: vnet.Symmetric, clientNAT: random, hostNAT: random},
		{name: "random symmetric / random symmetric, near relay node", client: vnet.Symmetric, host: vnet.Symmetric, clientNAT: random, hostNAT: random, node: true},
		{name: "port-restricted pair, UDP between them blocked, near relay node", client: vnet.PortRestrictedCone, host: vnet.PortRestrictedCone, blocked: true, node: true},
	}
}

// timingRun is what one dial of the report measured.
type timingRun struct {
	path                                               Path
	rendezvous, nat, intro, hostAnswer, punch, connect time.Duration
	login, command, total                              time.Duration
	relayStarted                                       bool
}

// TestConnectTiming measures each step of a dial by ID between the pairs
// of networks above, on the virtual network with the distances above, and
// prints a table of the medians. It asserts nothing about time and runs
// only on request:
//
//	REMOHOP_BENCH_REPORT=1 go test ./internal/dial -run TestConnectTiming -v -count=1
//
// REMOHOP_BENCH_RUNS sets the dials per pair (3 by default). The columns:
// rendezvous (connection to the server up), nat (the rest of this side's
// NAT measurement), intro (the connect request's round trip through the
// server to the host and back; answer is the host's own part of it),
// punch (from the introduction to the first direct path, or to the start
// of the relay when the relay won), connect (the QUIC handshake over that
// path, or the whole relay setup), login, command (the first stream's
// round trip) and total (from Dial to the first command's answer).
func TestConnectTiming(t *testing.T) {
	if os.Getenv("REMOHOP_BENCH_REPORT") == "" {
		t.Skip("set REMOHOP_BENCH_REPORT=1 to print timings")
	}
	runs := 3
	if n, err := strconv.Atoi(os.Getenv("REMOHOP_BENCH_RUNS")); err == nil && n > 0 {
		runs = n
	}
	t.Cleanup(nat.SetSpraySeedForTest(42))
	// The hosts of earlier dials keep their spares a few seconds.
	t.Cleanup(nat.SetSpareLimitForTest(1 << 14))
	var rows []string
	only := os.Getenv("REMOHOP_BENCH_PAIR")
	for _, p := range timingPairs() {
		if only != "" && !strings.Contains(p.name, only) {
			continue
		}
		t.Run(p.name, func(t *testing.T) {
			var all []timingRun
			failed := 0
			for range runs {
				r, err := timeOneDial(t, p)
				if err != nil {
					// On a lossy network a dial may fail: the report counts it.
					if timingLoss == 0 {
						t.Fatalf("dial: %v", err)
					}
					t.Logf("failed after %s: %v", r.total.Round(time.Millisecond), err)
					failed++
					continue
				}
				t.Logf("%s: punch %s, connect %s, total %s, relay started %v", r.path, r.punch, r.connect, r.total, r.relayStarted)
				all = append(all, r)
			}
			row := timingRow(p.name, all)
			if failed > 0 {
				row += fmt.Sprintf(" %d of %d dials failed |", failed, runs)
			}
			rows = append(rows, row)
		})
	}
	t.Logf("one way: client-server %s, host-server %s, client-host %s, loss %.0f%%; medians of %d dials\n%s\n%s",
		timingClientServer, timingHostServer, timingClientHost, 100*timingLoss, runs, timingHeader, strings.Join(rows, "\n"))
}

const timingHeader = "| pair | path | rendezvous | nat | intro (answer) | punch | connect | login | command | total |\n" +
	"|---|---|---|---|---|---|---|---|---|---|"

func timingRow(name string, runs []timingRun) string {
	if len(runs) == 0 {
		return fmt.Sprintf("| %s | none |", name)
	}
	med := func(f func(timingRun) time.Duration) string {
		v := make([]time.Duration, 0, len(runs))
		for _, r := range runs {
			v = append(v, f(r))
		}
		slices.Sort(v)
		return strconv.FormatInt(v[len(v)/2].Milliseconds(), 10)
	}
	paths := map[Path]int{}
	relays := 0
	for _, r := range runs {
		paths[r.path]++
		if r.relayStarted {
			relays++
		}
	}
	var ps []string
	for p, n := range paths {
		ps = append(ps, fmt.Sprintf("%s×%d", p, n))
	}
	slices.Sort(ps)
	path := strings.Join(ps, " ")
	if relays > 0 {
		path += fmt.Sprintf(" (relay started %d×)", relays)
	}
	return fmt.Sprintf("| %s | %s | %s | %s | %s (%s) | %s | %s | %s | %s | %s |", name, path,
		med(func(r timingRun) time.Duration { return r.rendezvous }),
		med(func(r timingRun) time.Duration { return r.nat }),
		med(func(r timingRun) time.Duration { return r.intro }),
		med(func(r timingRun) time.Duration { return r.hostAnswer }),
		med(func(r timingRun) time.Duration { return r.punch }),
		med(func(r timingRun) time.Duration { return r.connect }),
		med(func(r timingRun) time.Duration { return r.login }),
		med(func(r timingRun) time.Duration { return r.command }),
		med(func(r timingRun) time.Duration { return r.total }))
}

// answerLog records how long the host took to answer each introduction
// (its "connection request" debug line).
type answerLog struct {
	mu   sync.Mutex
	took []time.Duration
}

func (a *answerLog) Enabled(context.Context, slog.Level) bool { return true }
func (a *answerLog) WithAttrs([]slog.Attr) slog.Handler       { return a }
func (a *answerLog) WithGroup(string) slog.Handler            { return a }
func (a *answerLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "connection request" {
		return nil
	}
	r.Attrs(func(at slog.Attr) bool {
		if at.Key == "answer_after" {
			if d, err := time.ParseDuration(at.Value.String()); err == nil {
				a.mu.Lock()
				a.took = append(a.took, d)
				a.mu.Unlock()
			}
		}
		return true
	})
	return nil
}

func (a *answerLog) last() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.took) == 0 {
		return 0
	}
	return a.took[len(a.took)-1]
}

// timeOneDial sets up a fresh world for p, dials once and measures. For a
// dial that failed it returns the error and how long the dial took.
func timeOneDial(t *testing.T, p timingPair) (timingRun, error) {
	t.Helper()
	const server, clientIP, hostIP = "198.51.100.1", "203.0.113.10", "203.0.113.20"
	var w *vnetWorld
	if p.node {
		w = newNodeWorld(t, signal.RelayConfig{}, true).vnetWorld
	} else {
		w = relayWorld(t, &signal.RelayConfig{})
	}
	w.net.SetPathLatency(clientIP, server, timingClientServer)
	w.net.SetPathLatency(hostIP, server, timingHostServer)
	w.net.SetPathLatency(clientIP, hostIP, timingClientHost)
	w.net.SetLoss(timingLoss)
	box := func(ip string, kind vnet.NATKind, setup func(*vnet.NAT)) *vnet.NAT {
		b := w.net.NAT(ip, kind)
		if setup != nil {
			setup(b)
		}
		return b
	}
	clientBox := box(clientIP, p.client, p.clientNAT)
	clientBox.SetIsolation(p.isolated)
	var hh *vnet.Host
	var hostBox *vnet.NAT
	if p.sameLAN {
		hostBox, hh = clientBox, clientBox.Host("192.168.1.20")
	} else {
		hostBox = box(hostIP, p.host, p.hostNAT)
		hh = hostBox.Host("10.0.0.20")
	}
	answers := &answerLog{}
	pc := hh.MustListen(0)
	cfg := hostd.Config{Signal: vnetSignal, PacketConn: pc, Logger: slog.New(answers),
		Locals:      func() []netip.Addr { return []netip.Addr{hh.Addr()} },
		ListenSpare: listenOn(hh)}
	if p.mapped {
		fwd := hostBox.Forward(41641, pc.LocalAddr().(*net.UDPAddr).AddrPort())
		cfg.Mapped = func() netip.AddrPort { return fwd }
	}
	host := startHost(t, cfg)
	waitFor(t, func() bool { return host.Status().NAT != string(nat.TypeUnknown) })
	hostBox.Burn(p.hostBurn)
	beforePunch = func(int) { clientBox.Burn(p.clientBurn) }
	defer func() { beforePunch = nil }()

	ch := clientBox.Host("192.168.1.10")
	opts := w.options(ch, host.Password())
	opts.PacketConn.Close()
	opts.PacketConn, opts.PunchTime = nil, 0
	opts.Listen = func() (net.PacketConn, error) {
		pc, err := ch.Listen(0)
		if p.blocked && p.node {
			return onlyTo{pc, []netip.Addr{netip.MustParseAddr(server), netip.MustParseAddr(nodeIP)}}, err
		}
		if p.blocked {
			return serverOnly{pc}, err
		}
		return pc, err
	}
	if p.noSpares {
		opts.Listen, opts.PacketConn = nil, ch.MustListen(0)
	}
	var steps []step
	testHookTimeline = func(s []step) { steps = s }
	defer func() { testHookTimeline = nil }()

	start := time.Now()
	conn, err := Dial(testCtx(t), host.ID(), opts)
	if err != nil {
		return timingRun{total: time.Since(start)}, err
	}
	defer conn.Close()
	dialled := time.Since(start)
	echo(t, conn)
	total := time.Since(start)

	at := func(name string) (time.Duration, bool) {
		for i := len(steps) - 1; i >= 0; i-- {
			if steps[i].name == name {
				return steps[i].at, true
			}
		}
		return 0, false
	}
	must := func(name string) time.Duration {
		d, ok := at(name)
		if !ok {
			t.Fatalf("no %q step in %v", name, steps)
		}
		return d
	}
	r := timingRun{path: InfoOf(conn).Path, command: total - dialled, total: total, hostAnswer: answers.last()}
	r.rendezvous = must(stepRendezvous)
	r.nat = must(stepNAT) - r.rendezvous
	intro := must(stepIntroduction)
	r.intro = intro - must(stepNAT)
	quic := must(stepQUIC)
	r.login = must(stepLogin) - quic
	relayStart, started := at(stepRelayStart)
	r.relayStarted = started
	if r.path == PathRelayed {
		r.punch = relayStart - intro
		r.connect = quic - relayStart
	} else {
		path := must(stepPath)
		r.punch = path - intro
		r.connect = quic - path
	}
	return r, nil
}
