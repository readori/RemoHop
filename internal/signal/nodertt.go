package signal

import (
	"context"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/nat"
)

// A peer measures its round trips to the rendezvous server's relay nodes
// (nodes.go) with reflect requests, which nodes answer on the address the
// server lists, and reports them: a host in its answers to offers, a client
// in its relay request. The server then relays through the node nearest to
// both.
//
// The requests go out from a socket of their own (nat.Socket.ListenSpare),
// never from the one a punch runs on: each node is a new destination, for
// which a symmetric NAT would open a new mapping between the measurement of
// its ports and the punch. A peer without such a socket measures nothing,
// and the server treats it as an older peer would be treated when it
// chooses.
//
// A host measures when it registers and then every nodeRTTRefresh, and
// nodes it hears of in an offer at once; a client measures as soon as it
// is introduced, while its punch runs, and its relay request waits for the
// measurement at most nodeRTTGrace from its start.

var (
	// nodeRTTRefresh is how long a measurement is used.
	nodeRTTRefresh atomic.Int64
	// nodeRTTGrace bounds how long a relay request waits for a client's
	// measurement still under way.
	nodeRTTGrace atomic.Int64
)

func init() {
	nodeRTTRefresh.Store(int64(10 * time.Minute))
	nodeRTTGrace.Store(int64(300 * time.Millisecond))
}

// nodeRTTTimeout bounds one measurement.
const nodeRTTTimeout = 1500 * time.Millisecond

// maxKnownNodes bounds the node addresses a connection remembers, as the
// addresses a relay of the server may be at.
const maxKnownNodes = 4 * maxNodes

// nodeRTTs is what a Client knows about the server's relay nodes.
type nodeRTTs struct {
	mu      sync.Mutex
	current []netip.AddrPort // the nodes the server listed last
	known   []netip.AddrPort // every node it listed on this connection, most recent last
	rtt     map[netip.AddrPort]rttSample
	running chan struct{} // closed when the measurement under way ends
	started time.Time
	changed chan struct{} // closed, and replaced, when a round trip arrives
}

type rttSample struct {
	d  time.Duration
	at time.Time
}

// parseNodes reads the server's list of relay nodes: at most maxNodes
// well-formed addresses. The server is not trusted, but all a list makes
// a peer do is send each address a few reflect requests.
func parseNodes(in []string) []netip.AddrPort {
	var out []netip.AddrPort
	for _, s := range in {
		if len(out) == maxNodes {
			break
		}
		if len(s) > maxCandidateLn {
			continue
		}
		ap, err := netip.ParseAddrPort(s)
		if err != nil {
			continue
		}
		ap = netip.AddrPortFrom(ap.Addr().Unmap().WithZone(""), ap.Port())
		if ap.Port() == 0 || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() || slices.Contains(out, ap) {
			continue
		}
		out = append(out, ap)
	}
	return out
}

// noteNodes records the nodes of an answer from the server (none if the
// list is empty) and, if any lack a fresh measurement, measures them in the
// background.
func (c *Client) noteNodes(list []string) {
	if c.bridged {
		return // only the server's own relay reaches a bridged peer
	}
	nodes := parseNodes(list)
	n := &c.nodes
	n.mu.Lock()
	n.current = nodes
	for _, a := range nodes {
		n.known = slices.DeleteFunc(n.known, func(k netip.AddrPort) bool { return k == a })
		n.known = append(n.known, a)
	}
	if over := len(n.known) - maxKnownNodes; over > 0 {
		n.known = slices.Delete(n.known, 0, over)
	}
	n.mu.Unlock()
	if len(nodes) > 0 {
		c.measureNodes(false)
	}
}

// measureNodes measures the current nodes in the background: those
// without a fresh measurement, or all of them with all. Only one
// measurement runs at a time.
func (c *Client) measureNodes(all bool) {
	listen := c.sock.ListenSpare
	if listen == nil || c.bridged {
		return
	}
	n := &c.nodes
	n.mu.Lock()
	if n.running != nil {
		n.mu.Unlock()
		return
	}
	var stale []netip.AddrPort
	for _, a := range n.current {
		if r, ok := n.rtt[a]; all || !ok || time.Since(r.at) > time.Duration(nodeRTTRefresh.Load()) {
			stale = append(stale, a)
		}
	}
	if len(stale) == 0 {
		n.mu.Unlock()
		return
	}
	done := make(chan struct{})
	n.running, n.started = done, time.Now()
	n.mu.Unlock()
	go func() {
		defer func() {
			n.mu.Lock()
			n.running = nil
			n.mu.Unlock()
			close(done)
		}()
		pc, err := listen()
		if err != nil {
			return
		}
		defer pc.Close()
		ctx, cancel := context.WithTimeout(c.q.Context(), nodeRTTTimeout)
		defer cancel()
		got := nat.MeasureRTT(ctx, pc, stale, func(a netip.AddrPort, d time.Duration) {
			c.setRTT(a, d)
		})
		// A node that did not answer is forgotten, so that a measurement
		// from before it went away does not linger.
		n.mu.Lock()
		for _, a := range stale {
			if _, ok := got[a]; !ok {
				delete(n.rtt, a)
			}
		}
		n.mu.Unlock()
	}()
}

func (c *Client) setRTT(a netip.AddrPort, d time.Duration) {
	n := &c.nodes
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.rtt == nil {
		n.rtt = map[netip.AddrPort]rttSample{}
	}
	// The shortest of one measurement's samples; a new measurement
	// starts afresh.
	if r, ok := n.rtt[a]; ok && r.at.After(n.started) && r.d <= d {
		return
	}
	n.rtt[a] = rttSample{d: d, at: time.Now()}
	if n.changed != nil {
		close(n.changed)
		n.changed = nil
	}
}

// nodeRTTReport is what to report of the round trips to the current
// nodes. With wait, a measurement under way is waited for until each node
// has answered once, at most nodeRTTGrace after it started.
func (c *Client) nodeRTTReport(ctx context.Context, wait bool) []NodeRTT {
	n := &c.nodes
	for wait {
		n.mu.Lock()
		running, started := n.running, n.started
		missing := false
		for _, a := range n.current {
			if r, ok := n.rtt[a]; !ok || !r.at.After(started) {
				missing = true
			}
		}
		if running == nil || !missing {
			n.mu.Unlock()
			break
		}
		if n.changed == nil {
			n.changed = make(chan struct{})
		}
		changed := n.changed
		n.mu.Unlock()
		t := time.NewTimer(time.Until(started.Add(time.Duration(nodeRTTGrace.Load()))))
		select {
		case <-running:
		case <-changed:
		case <-t.C:
			wait = false
		case <-ctx.Done():
			wait = false
		}
		t.Stop()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []NodeRTT
	for _, a := range n.current {
		if r, ok := n.rtt[a]; ok && time.Since(r.at) < 2*time.Duration(nodeRTTRefresh.Load()) {
			out = append(out, NodeRTT{Node: a.String(), MS: int(max(r.d.Milliseconds(), 1))})
		}
	}
	return out
}

// relayAny says whether this side can use a relay that is not on the
// server: any but a bridged one.
func (c *Client) relayAny() bool { return !c.bridged && !c.oldPeer }

// relayAt is where a relay the server names is: relay_addr if it names one
// (only an address of a node the server listed on this connection, or the
// server's own), otherwise relay_port on the server.
func (c *Client) relayAt(addr string, port int) (netip.AddrPort, bool) {
	if addr == "" {
		if port <= 0 || port > 65535 {
			return netip.AddrPort{}, false
		}
		return netip.AddrPortFrom(c.server.Addr(), uint16(port)), true
	}
	ap, ok := parseAddr(addr)
	if !ok || ap.Port() == 0 || c.bridged {
		return netip.AddrPort{}, false
	}
	if ap.Addr() == c.server.Addr() {
		return ap, true
	}
	n := &c.nodes
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, k := range n.known {
		if k.Addr() == ap.Addr() {
			return ap, true
		}
	}
	return netip.AddrPort{}, false
}

// refreshNodes measures a registered host's nodes again every
// nodeRTTRefresh, until the connection ends.
func (c *Client) refreshNodes() {
	t := time.NewTicker(time.Duration(nodeRTTRefresh.Load()))
	defer t.Stop()
	for {
		select {
		case <-c.q.Context().Done():
			return
		case <-t.C:
			c.measureNodes(true)
		}
	}
}
