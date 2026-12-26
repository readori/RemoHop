package signal

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/quic-go"
)

// # Relay nodes
//
// A rendezvous server can relay through machines elsewhere, so that two
// peers far from the server but near each other do not send every packet
// of a relayed session round the world. A relay node (`remohop signal
// --relay-node`) runs only the relay: it holds an authenticated QUIC
// connection to its rendezvous server, from the same UDP socket on which
// it answers reflect requests, and serves the relay sessions the server
// hands it with the same code (nat.ServeRelayKey) the server's own relay
// uses. Everything that decides whether a session is relayed (the budget,
// the per-address caps, the deny list, the tiers) stays on the server;
// a node has no accounts and no per-user data, and learns nothing about a
// session but its relay key and its rate.
//
// On the node's connection:
//
//	node (node → server, once, first)
//	  → {t:"node", v:1, key, max_sessions, public_addr?, resume?}
//	  ← {ok, challenge}
//	  → {sig}       Ed25519 over nodeProofLabel ‖ challenge ‖ TLS exporter
//	  ← {ok, you, resume?}   you: the node's address, which peers are told
//
//	node-relay (server → node, on a stream the server opens)
//	  → {t:"node-relay", v:1, sid, relay_key, rate, idle_ms}
//	  ← {ok, relay_port}
//
//	node-usage (node → server, every nodeReportEvery and when a session ends)
//	  → {t:"node-usage", v:1}
//	  → {usage:[{sid, bytes, end?}, ...]}   at most maxNodeUsage entries
//	  ← {ok}
//
//	node-resume (node → server, first thing after a node that served
//	sessions when it lost its connection connected again, if both sides
//	said resume)
//	  → {t:"node-resume", v:1}
//	  → {usage:[{sid, bytes, end?}, ...], last?}   as many as it takes
//	  ← {ok, kept:[sid, ...]}
//
// A node's sessions outlive its connection to the server by nodeGrace
// (resume in the hello and in its answer say that a side does this; with
// a side that does not, they end with the connection, as before). The
// node keeps relaying them and, once it is back, reports each with its
// bytes so far. The server takes back those it holds for a node of the
// same key, counts their bytes since the last report as a usage report
// would, and answers with them; the node ends the others. With last, the
// server ends what it still holds for the node and was not reported.
// Sessions not taken back within nodeGrace end on both sides; a server
// that restarted holds none and takes none back.
//
// The node is admitted only if its key is in the operator's list
// (--relay-nodes FILE), and it pins the server's key. Its connection
// carries node requests only: a node cannot register a host, ask for an
// introduction or a relay, or start a session; the server accepts usage
// only for sessions it handed that node, and no more bytes than the
// session's rate allows.
//
// The address peers are told for a node is, in this order: the one the
// operator's list pins for its key; the one the node names itself
// (public_addr, from --public-addr: a node behind a 1:1 NAT, or with
// several addresses), if the server's reflect probe is answered there;
// where its connection comes from (nodeAddress). Its relay ports are on
// the same IP address, under their own numbers.
//
// The server lists up to maxNodes nodes (their address, where they answer
// reflect requests) to peers, which measure their round trips to them and
// report them (proto.go). With more nodes up than that, each peer gets its
// own selection (preselectNodes). For a relayed session it tries, in
// order, the relays orderRelays puts first among the nodes listed to both
// peers: the node with the smallest sum of the two peers' round trips if
// it is nearer than the server, otherwise the server's own relay, then the
// others. A node that is full, gone or does not acknowledge within
// nodeAckTimeout is skipped.

const (
	// maxNodes bounds the nodes listed to peers, and so the round trips
	// they measure and report.
	maxNodes = 8
	// maxNodeSessions bounds the sessions a node may say it takes.
	maxNodeSessions = 1024
	// maxNodeUsage bounds the entries of one usage report, maxNodeMsg its
	// size.
	maxNodeUsage = 128
	maxNodeMsg   = 16 << 10
	nodeSIDSize  = 8
	// maxRelayTries bounds the relays one relay request tries.
	maxRelayTries = 3
	// nodeMargin is how much nearer (summed milliseconds) a node must be
	// than the server for the server to hand it a session: a node costs a
	// round trip to set up, and a few milliseconds are no gain.
	nodeMargin = 5
	// maxRTTms bounds a round trip a peer may report.
	maxRTTms = 10_000
	// maxOrphans bounds the lost connections of one node whose sessions
	// the server holds at once.
	maxOrphans = 4

	// nodeProbeTimeout bounds the server's check of an address a node
	// names itself.
	nodeProbeTimeout = 1500 * time.Millisecond

	nodeProofLabel    = "remohop-signal-node/1"
	nodeExporterLabel = "EXPORTER-remohop-signal-node"
)

// Timings of relay nodes; atomic so that tests can shorten them while
// other tests' servers and nodes run.
var (
	nodeAckTimeout  atomic.Int64 // a node's answer to a session
	nodeReportEvery atomic.Int64 // a node's usage reports
	nodeGrace       atomic.Int64 // how long sessions outlive a node's connection
)

func init() {
	nodeAckTimeout.Store(int64(2 * time.Second))
	nodeReportEvery.Store(int64(5 * time.Second))
	nodeGrace.Store(int64(60 * time.Second))
}

// nodeQuiet is how long a node session may go without a usage report
// before the server takes it for ended.
func nodeQuiet() time.Duration { return 6*time.Duration(nodeReportEvery.Load()) + time.Minute }

func nodeMessage(challenge, exporter []byte) []byte {
	msg := make([]byte, 0, len(nodeProofLabel)+len(challenge)+len(exporter))
	msg = append(msg, nodeProofLabel...)
	msg = append(msg, challenge...)
	return append(msg, exporter...)
}

// ---- the list of allowed nodes ------------------------------------------

// nodeList is the parsed --relay-nodes file: node keys, their names, and
// the addresses the operator pinned for some of them.
type nodeList struct {
	names map[[32]byte]string
	addrs map[[32]byte]netip.AddrPort // port 0: the IP address only
}

// parseNodeList reads one node per line: its key as `remohop signal
// --relay-node --show-key` prints it, optionally followed by a name for the
// logs and then by the address peers are to reach it at (IP or IP:PORT,
// which overrides what the node says); "#" starts a comment.
func parseNodeList(b []byte) (*nodeList, error) {
	l := &nodeList{names: map[[32]byte]string{}, addrs: map[[32]byte]netip.AddrPort{}}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for n := 1; sc.Scan(); n++ {
		line, _, _ := strings.Cut(sc.Text(), "#")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) > 3 {
			return nil, fmt.Errorf("line %d: a node key, then optionally a name and an address", n)
		}
		k, err := auth.DecodeKey(fields[0])
		if err != nil {
			return nil, fmt.Errorf("line %d: %q is not a relay node key", n, fields[0])
		}
		name := ""
		if len(fields) >= 2 {
			name = fields[1]
			if !validNodeName(name) {
				return nil, fmt.Errorf("line %d: node name %q: use up to 32 letters, digits, '.', '_' or '-'", n, name)
			}
		} else {
			name = auth.EncodeKey(k)[:8]
		}
		if len(fields) == 3 {
			a, ok := parseNodeAddr(fields[2])
			if !ok {
				return nil, fmt.Errorf("line %d: %q is not an address peers can reach (IP or IP:PORT)", n, fields[2])
			}
			l.addrs[[32]byte(k)] = a
		}
		l.names[[32]byte(k)] = name
	}
	return l, sc.Err()
}

// parseNodeAddr reads an address a node is to be reached at: an IP
// address, or IP:PORT (port 0 in the result: none given). It must be one
// a peer can send to: not unspecified, multicast or broadcast, and with
// no zone.
func parseNodeAddr(s string) (netip.AddrPort, bool) {
	if s == "" || len(s) > maxCandidateLn {
		return netip.AddrPort{}, false
	}
	ap, err := netip.ParseAddrPort(s)
	if err != nil {
		a, err := netip.ParseAddr(s)
		if err != nil {
			return netip.AddrPort{}, false
		}
		ap = netip.AddrPortFrom(a, 0)
	} else if ap.Port() == 0 {
		return netip.AddrPort{}, false
	}
	a := ap.Addr().Unmap()
	if a.Zone() != "" || a.IsUnspecified() || a.IsMulticast() || a == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(a, ap.Port()), true
}

func validNodeName(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func (l *nodeList) name(k []byte) (string, bool) {
	if l == nil || len(k) != ed25519.PublicKeySize {
		return "", false
	}
	n, ok := l.names[[32]byte(k)]
	return n, ok
}

// pinned is the address the list pins for a node, if any (port 0: the IP
// address only).
func (l *nodeList) pinned(k [32]byte) (netip.AddrPort, bool) {
	if l == nil {
		return netip.AddrPort{}, false
	}
	a, ok := l.addrs[k]
	return a, ok
}

// nodesFile keeps a node list current with its file, as denyFile does.
type nodesFile struct {
	path string
	log  *slog.Logger
	cur  atomic.Pointer[nodeList]

	mu    sync.Mutex
	mtime time.Time
	size  int64
}

// reload re-reads the file if it changed (or if force); it reports whether
// it did. A file that cannot be read or parsed leaves the previous list in
// force.
func (f *nodesFile) reload(force bool) (bool, error) {
	if f == nil {
		return false, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	fi, err := os.Stat(f.path)
	if err != nil {
		return false, fmt.Errorf("--relay-nodes: %w", err)
	}
	if !force && fi.ModTime().Equal(f.mtime) && fi.Size() == f.size {
		return false, nil
	}
	b, err := os.ReadFile(f.path)
	if err != nil {
		return false, fmt.Errorf("--relay-nodes: %w", err)
	}
	l, err := parseNodeList(b)
	if err != nil {
		return false, fmt.Errorf("--relay-nodes %s: %w", f.path, err)
	}
	f.mtime, f.size = fi.ModTime(), fi.Size()
	f.cur.Store(l)
	if f.log != nil {
		f.log.Info("relay node list loaded", "nodes", len(l.names))
	}
	return true, nil
}

func (f *nodesFile) list() *nodeList {
	if f == nil {
		return nil
	}
	return f.cur.Load()
}

// ---- nodes and their sessions -------------------------------------------

// relayNode is a connected relay node.
type relayNode struct {
	c    *serverConn
	key  [32]byte
	name string
	max  int // sessions it takes at once
	// public is the address peers are told, if the list pinned it or the
	// node named it (nodeAddress); pin is what the list pinned then.
	public netip.AddrPort
	pin    netip.AddrPort
	// resume: the node keeps its sessions when it loses its connection
	// (nodeGrace).
	resume bool
	since  time.Time // when it connected
	// Guarded by Server.mu. gone: the connection ended (or was replaced);
	// dropped: the node is no longer listed, and its sessions end with it.
	sessions      map[[nodeSIDSize]byte]*nodeSession
	gone, dropped bool
}

// addr is where peers reach the node, and where it answers reflect
// requests: its public address, or where its connection comes from.
func (n *relayNode) addr() netip.AddrPort {
	if n.public.IsValid() {
		return n.public
	}
	return n.c.current()
}

// nodeStat is what the server counts of a node for its operator's panel,
// by key, in memory: it starts afresh when the server does.
type nodeStat struct {
	month string // the month of bytes (UTC, monthOf)
	bytes int64  // relayed this month, as the node reported it
	// chosen counts the sessions the node got with both peers' round trips
	// to it measured, as the choice intends; last is when it last got one.
	chosen int64
	last   time.Time
}

// nodeStatLocked is node key's stat, as of now. s.mu must be held.
func (s *Server) nodeStatLocked(key [32]byte, now time.Time) *nodeStat {
	st := s.nodeStats[key]
	if st == nil {
		st = &nodeStat{}
		s.nodeStats[key] = st
	}
	if m := monthOf(now); st.month != m {
		st.month, st.bytes = m, 0
	}
	return st
}

// noteChosen counts a session that went to node n on its round trips.
func (s *Server) noteChosen(n *relayNode) {
	now := time.Now()
	s.mu.Lock()
	st := s.nodeStatLocked(n.key, now)
	st.chosen++
	st.last = now
	s.mu.Unlock()
}

// nodeSession is a relay session the server handed a node.
type nodeSession struct {
	sid                [nodeSIDSize]byte
	node               *relayNode
	rate               int
	start              time.Time
	client, host       netip.AddrPort // for the log
	clientKey, hostKey []byte
	release            func()
	// Guarded by Server.mu.
	bytes int64
	heard time.Time
}

// handleNode admits a relay node, on the request that makes its connection
// a node's.
func (s *Server) handleNode(c *serverConn, st *quic.Stream, req *request, fail failFunc) {
	if s.nodeFile == nil {
		fail(CodeBadRequest, "this rendezvous server takes no relay nodes", 0)
		return
	}
	if c.bridged {
		fail(CodeBadRequest, "a relay node must reach the server over UDP", 0)
		return
	}
	if ok, wait := s.registers.allow(c.source); !ok {
		fail(CodeRateLimited, "too many registrations", wait)
		return
	}
	if len(req.Key) != ed25519.PublicKeySize {
		fail(CodeBadRequest, "malformed key", 0)
		return
	}
	challenge := make([]byte, challengeSize)
	if _, err := rand.Read(challenge); err != nil {
		fail(CodeBadRequest, "internal error", 0)
		return
	}
	if err := writeMsg(st, response{OK: true, Challenge: challenge}); err != nil {
		return
	}
	var p proof
	if err := readMsg(st, &p); err != nil {
		return
	}
	cs := c.q.ConnectionState().TLS
	exporter, err := cs.ExportKeyingMaterial(nodeExporterLabel, nil, 32)
	if err != nil || !ed25519.Verify(ed25519.PublicKey(req.Key), nodeMessage(challenge, exporter), p.Sig) {
		fail(CodeBadRequest, "proof of key possession failed", 0)
		return
	}
	list := s.nodeFile.list()
	name, ok := list.name(req.Key)
	if !ok {
		s.log.Warn("refused a relay node whose key is not in the --relay-nodes list", "addr", c.addr, "key", auth.EncodeKey(req.Key))
		fail(CodeNotAllowed, "this relay node's key is not in the rendezvous server's --relay-nodes list", 0)
		return
	}
	// Only now, from a node the operator listed, is the address it names
	// itself considered.
	pin, _ := list.pinned([32]byte(req.Key))
	public := s.nodeAddress(c, name, pin, req.PublicAddr)
	c.regMu.Lock()
	defer c.regMu.Unlock()
	if c.id.Load() != nil || c.node.Load() != nil {
		fail(CodeBadRequest, "this connection is registered already", 0)
		return
	}
	n := &relayNode{c: c, key: [32]byte(req.Key), name: name, max: min(max(req.MaxSessions, 1), maxNodeSessions),
		public: public, pin: pin, resume: req.Resume, since: time.Now(), sessions: map[[nodeSIDSize]byte]*nodeSession{}}
	s.mu.Lock()
	old := s.nodes[n.key]
	var ended []*nodeSession
	if old != nil {
		// At once rather than when the end of its connection is noticed,
		// so that this connection can take its sessions back.
		ended = s.detachLocked(old)
	}
	s.nodes[n.key] = n
	s.mu.Unlock()
	c.node.Store(n)
	if old != nil {
		old.c.q.CloseWithError(closeReplaced, "the relay node connected again")
	}
	for _, sess := range ended {
		s.endNodeSession(sess, "the relay node disconnected")
	}
	s.log.Info("relay node up", "node", name, "addr", n.addr(), "max_sessions", n.max)
	writeMsg(st, response{OK: true, You: n.addr().String(), Resume: true})
}

// nodeAddress decides where peers are to reach a listed node: at the
// address its line in the list pins (pin; without a port there, at the
// port the node names, or else the one its connection comes from);
// otherwise at the address the node names itself (claim, from
// --public-addr), but only if the node answers a reflect request there, so
// that a node cannot point peers' probes and relayed traffic at a machine
// that is not a RemoHop relay; otherwise where its connection comes from,
// which follows the connection (the zero address).
func (s *Server) nodeAddress(c *serverConn, name string, pin netip.AddrPort, claim string) netip.AddrPort {
	seen := c.current()
	named, ok := parseNodeAddr(claim)
	if !ok && claim != "" {
		s.log.Warn("relay node named a malformed public address; peers are told the address it connects from", "node", name)
	}
	if pin.IsValid() {
		port := pin.Port()
		if port == 0 && ok {
			port = named.Port()
		}
		if port == 0 {
			port = seen.Port()
		}
		return netip.AddrPortFrom(pin.Addr(), port)
	}
	if !ok {
		return netip.AddrPort{}
	}
	if named.Port() == 0 {
		named = netip.AddrPortFrom(named.Addr(), seen.Port())
	}
	if named == seen {
		return netip.AddrPort{}
	}
	if !s.probeNode(named) {
		s.log.Warn("relay node named a public address where it does not answer the server's probe; peers are told the address it connects from",
			"node", name, "public_addr", named, "addr", seen)
		return netip.AddrPort{}
	}
	return named
}

// probeNode says whether a reflect request to a is answered within
// nodeProbeTimeout. It goes out from a socket of the server's relay.
func (s *Server) probeNode(a netip.AddrPort) bool {
	rc := s.cfg.Relay
	if rc == nil || rc.Listen == nil {
		return false
	}
	pc, err := rc.Listen()
	if err != nil {
		return false
	}
	defer pc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), nodeProbeTimeout)
	defer cancel()
	var answered atomic.Bool
	nat.MeasureRTT(ctx, pc, []netip.AddrPort{a}, func(netip.AddrPort, time.Duration) {
		answered.Store(true)
		cancel()
	})
	return answered.Load()
}

// nodeGone forgets a node whose connection ended. Its sessions end with it,
// unless it keeps them (resume): then the server holds them for nodeGrace,
// for the node to take back when it connects again.
func (s *Server) nodeGone(n *relayNode) {
	s.mu.Lock()
	if n.gone {
		s.mu.Unlock()
		return // replaced by a new connection, and dealt with then
	}
	ended := s.detachLocked(n)
	held := 0
	if slices.Contains(s.orphans[n.key], n) {
		held = len(n.sessions)
	}
	s.mu.Unlock()
	for _, sess := range ended {
		s.endNodeSession(sess, "the relay node disconnected")
	}
	if held > 0 {
		s.log.Info("relay node down; its sessions are held for it to come back", "node", n.name, "sessions", held,
			"for", time.Duration(nodeGrace.Load()))
	} else {
		s.log.Info("relay node down", "node", n.name, "sessions_ended", len(ended))
	}
}

// detachLocked takes node n off the connected nodes, once. It returns the
// sessions n served, to be ended, unless n keeps them: then the server
// holds them (n becomes an orphan) until n takes them back on a new
// connection or nodeGrace passes. s.mu must be held.
func (s *Server) detachLocked(n *relayNode) []*nodeSession {
	if n.gone {
		return nil
	}
	n.gone = true
	if s.nodes[n.key] == n {
		delete(s.nodes, n.key)
	}
	if len(n.sessions) == 0 {
		return nil
	}
	var ended []*nodeSession
	if !n.resume || n.dropped {
		for _, sess := range n.sessions {
			ended = append(ended, sess)
		}
		return ended
	}
	held := append(s.orphans[n.key], n)
	for len(held) > maxOrphans {
		for _, sess := range held[0].sessions {
			ended = append(ended, sess)
		}
		held = held[1:]
	}
	s.orphans[n.key] = held
	time.AfterFunc(time.Duration(nodeGrace.Load()), func() { s.expireOrphan(n) })
	return ended
}

// expireOrphan ends the sessions held for a lost node connection that
// were not taken back in time.
func (s *Server) expireOrphan(n *relayNode) {
	s.mu.Lock()
	var ended []*nodeSession
	if i := slices.Index(s.orphans[n.key], n); i >= 0 && s.relayCtx.Err() == nil {
		s.forgetOrphanLocked(n.key, i)
		for _, sess := range n.sessions {
			ended = append(ended, sess)
		}
	}
	s.mu.Unlock()
	for _, sess := range ended {
		s.endNodeSession(sess, "the relay node did not come back in time")
	}
}

func (s *Server) forgetOrphanLocked(key [32]byte, i int) {
	held := slices.Delete(s.orphans[key], i, i+1)
	if len(held) == 0 {
		delete(s.orphans, key)
	} else {
		s.orphans[key] = held
	}
}

// handleNodeResume gives a node that connected again the sessions it
// still serves and the server still holds for it (see the protocol).
func (s *Server) handleNodeResume(c *serverConn, st *quic.Stream, fail failFunc) {
	n := c.node.Load()
	var rep nodeUsageReport
	if err := readMsgN(st, &rep, maxNodeMsg); err != nil {
		return
	}
	if len(rep.Usage) > maxNodeUsage {
		fail(CodeBadRequest, "too many entries", 0)
		return
	}
	now := time.Now()
	var kept [][]byte
	var ended, dropped []*nodeSession
	var metered int64
	s.mu.Lock()
	if n.gone {
		s.mu.Unlock()
		fail(CodeBadRequest, "this connection was replaced", 0)
		return
	}
	for _, u := range rep.Usage {
		if len(u.SID) != nodeSIDSize {
			continue
		}
		sid := [nodeSIDSize]byte(u.SID)
		sess := n.sessions[sid]
		for i := 0; sess == nil && i < len(s.orphans[n.key]); i++ {
			o := s.orphans[n.key][i]
			if sess = o.sessions[sid]; sess != nil {
				delete(o.sessions, sid)
				sess.node = n
				n.sessions[sid] = sess
				if len(o.sessions) == 0 {
					s.forgetOrphanLocked(n.key, i)
				}
			}
		}
		if sess == nil {
			continue // not one this server knows (any more): the node ends it
		}
		d := sess.countLocked(u.Bytes, now)
		s.nodeStatLocked(n.key, now).bytes += d
		metered += d
		kept = append(kept, sid[:])
		if u.End {
			ended = append(ended, sess)
		}
	}
	if rep.Last {
		// What the node did not report it no longer serves.
		for _, o := range s.orphans[n.key] {
			for _, sess := range o.sessions {
				dropped = append(dropped, sess)
			}
		}
		delete(s.orphans, n.key)
	}
	s.mu.Unlock()
	if metered > 0 {
		s.meterRelayN(metered)
	}
	for _, sess := range ended {
		s.endNodeSession(sess, "ended")
	}
	for _, sess := range dropped {
		s.endNodeSession(sess, "the relay node no longer serves it")
	}
	if len(kept) > 0 || len(dropped) > 0 {
		s.log.Info("relay node took its sessions back", "node", n.name, "sessions", len(kept), "ended", len(dropped))
	}
	writeMsg(st, response{OK: true, Kept: kept})
}

// upNodesLocked returns the connected nodes in the order of their names.
// s.mu must be held.
func (s *Server) upNodesLocked() []*relayNode {
	out := make([]*relayNode, 0, len(s.nodes))
	for _, n := range s.nodes {
		if !n.gone {
			out = append(out, n)
		}
	}
	slices.SortFunc(out, func(a, b *relayNode) int {
		return cmp.Or(cmp.Compare(a.name, b.name), bytes.Compare(a.key[:], b.key[:]))
	})
	return out
}

// ---- which nodes a peer is told of -----------------------------------------

const (
	// maxBestNodes bounds the nodes a peer measured nearest that the server
	// keeps listing to it, and that it lists to a client of that peer.
	maxBestNodes = 3
	maxHintNodes = 2
	// exploreNodes is how many of maxNodes go round the other nodes.
	exploreNodes = 2
)

// nodeView is what the server told one peer of its relay nodes, and what
// it learnt from the peer's reports. It is guarded by Server.mu.
type nodeView struct {
	list []netip.AddrPort // the nodes listed last
	// known is every node listed on the connection, least recently listed
	// first, at most maxKnownNodes: as the peer keeps them, the nodes
	// whose relays it accepts (Client.relayAt).
	known []knownNode
	best  []netip.AddrPort // nearest first, by the last report
}

type knownNode struct {
	a     netip.AddrPort
	first time.Time // when it was first listed, since it was last forgotten
}

func (v *nodeView) knows(a netip.AddrPort) (time.Time, bool) {
	for _, k := range v.known {
		if k.a == a {
			return k.first, true
		}
	}
	return time.Time{}, false
}

// noteList records list as listed to the peer, as the peer does.
func (v *nodeView) noteList(list []netip.AddrPort, now time.Time) {
	v.list = list
	for _, a := range list {
		first := now
		v.known = slices.DeleteFunc(v.known, func(k knownNode) bool {
			if k.a == a {
				first = k.first
				return true
			}
			return false
		})
		v.known = append(v.known, knownNode{a: a, first: first})
	}
	if over := len(v.known) - maxKnownNodes; over > 0 {
		v.known = slices.Delete(v.known, 0, over)
	}
}

// nodeListFor lists the nodes' addresses for the peer of c, or nil. hint
// is the nodes the other peer of a session measured nearest, which a
// client is told of too so that both measure them.
func (s *Server) nodeListFor(c *serverConn, hint []netip.AddrPort) []string {
	if s.nodeFile == nil {
		return nil
	}
	s.mu.Lock()
	nodes := s.upNodesLocked()
	best := slices.Clone(c.nodeView.best)
	s.mu.Unlock()
	cands := make([]nodeCand, len(nodes))
	for i, n := range nodes {
		cands[i] = nodeCand{a: n.addr(), rtt: -1}
	}
	if len(nodes) > maxNodes {
		for i, n := range nodes {
			cands[i].rtt = rttOf(n.c.q)
		}
		// The selection changes every nodeRTTRefresh (a host measures its
		// nodes again then), and differs between connections.
		turn := c.seq + uint64(time.Now().UnixNano()/max(nodeRTTRefresh.Load(), 1))
		var picked []nodeCand
		for _, i := range preselectNodes(cands, best, hint, rttOf(c.q), turn) {
			picked = append(picked, cands[i])
		}
		cands = picked
	}
	list := make([]netip.AddrPort, len(cands))
	out := make([]string, len(cands))
	for i, n := range cands {
		list[i], out[i] = n.a, n.a.String()
	}
	s.mu.Lock()
	c.nodeView.noteList(list, time.Now())
	s.mu.Unlock()
	if len(out) == 0 {
		return nil
	}
	return out
}

// nearestNodes is what the peer of c measured nearest, by its last report.
func (s *Server) nearestNodes(c *serverConn) []netip.AddrPort {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(c.nodeView.best)
}

// nodeCand is a node as a candidate for a peer's list: its address, and
// the server's round trip to it in milliseconds, or -1.
type nodeCand struct {
	a   netip.AddrPort
	rtt int
}

// preselectNodes picks maxNodes of nodes (more than maxNodes, in the order
// of their names) to list to one peer, and returns their indexes in order.
// best is what the peer measured nearest before, hint what the other peer
// of a session did; peerRTT is the server's round trip to the peer, or -1.
//
// A peer cannot measure every node of a large deployment each time, and
// the server does not know where the peer is. It knows two round trips
// for each node: its own to the node and its own to the peer. By the
// triangle inequality the peer's round trip to a node is at least the
// difference of the two, so a node with a large difference is surely far
// from the peer, while one with a small difference may be near. That
// bound is cheap and never says a near node is far, so it orders the
// fill; where it is the same (nodes and peer all near the server) the sum
// of the two, an upper bound, breaks the tie. Round trips over the
// internet break the inequality now and then, so it is only an estimate.
// What a peer measured itself is better, so:
//
//   - first the up to maxBestNodes nodes it measured nearest last time;
//   - then up to maxHintNodes of hint: the client of a host is told of the
//     nodes the host measured nearest, so that both measure the same ones;
//   - then nodes by that bound, up to maxNodes - exploreNodes;
//   - and exploreNodes slots that go round the rest by turn, so that a
//     peer that stays connected measures every node in time and a node the
//     bound misjudges still gets its chance.
func preselectNodes(nodes []nodeCand, best, hint []netip.AddrPort, peerRTT int, turn uint64) []int {
	picked := make([]bool, len(nodes))
	var out []int
	pick := func(i int) {
		if !picked[i] && len(out) < maxNodes {
			picked[i] = true
			out = append(out, i)
		}
	}
	byAddr := func(list []netip.AddrPort, limit int) {
		got := 0
		for _, a := range list {
			if got == limit {
				return
			}
			if i := slices.IndexFunc(nodes, func(n nodeCand) bool { return n.a == a }); i >= 0 && !picked[i] {
				pick(i)
				got++
			}
		}
	}
	byAddr(best, maxBestNodes)
	byAddr(hint, maxHintNodes)
	order := make([]int, len(nodes))
	for i := range order {
		order[i] = i
	}
	bound := func(i int) (lo, hi int) {
		if r := nodes[i].rtt; r >= 0 && peerRTT >= 0 {
			return max(r-peerRTT, peerRTT-r), r + peerRTT
		}
		return math.MaxInt, math.MaxInt // unknown: after the others
	}
	slices.SortStableFunc(order, func(a, b int) int {
		la, ha := bound(a)
		lb, hb := bound(b)
		return cmp.Or(cmp.Compare(la, lb), cmp.Compare(ha, hb))
	})
	for _, i := range order {
		if len(out) >= maxNodes-exploreNodes {
			break
		}
		pick(i)
	}
	var rest []int
	for i := range nodes {
		if !picked[i] {
			rest = append(rest, i)
		}
	}
	for k := range min(exploreNodes, len(rest)) {
		pick(rest[(turn*exploreNodes+uint64(k))%uint64(len(rest))])
	}
	for _, i := range order {
		pick(i)
	}
	slices.Sort(out)
	return out
}

// rttView reads what the peer of c reports of its round trips to the
// nodes (parseRTTs), keyed by node address: a node in its last list that
// it did not report, although it was first listed before settled and so
// had time to measure it, is rttUnreachable; any other node is not in
// it, and so not measured. It also notes the nodes the peer measured
// nearest. An empty report is nil.
//
// A client waits for its measurement up to nodeRTTGrace before it asks
// for a relay, so for a client settled is that long ago; a host answers
// an offer without waiting, so for a host it is when the offer was made.
func (s *Server) rttView(c *serverConn, in []NodeRTT, settled time.Time) map[netip.AddrPort]int {
	m := parseRTTs(in)
	if len(m) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v := &c.nodeView
	for _, a := range v.list {
		if _, ok := m[a]; ok {
			continue
		}
		if first, ok := v.knows(a); ok && first.Before(settled) {
			m[a] = rttUnreachable
		}
	}
	var best []netip.AddrPort
	for a, d := range m {
		if d >= 0 {
			best = append(best, a)
		}
	}
	slices.SortFunc(best, func(a, b netip.AddrPort) int { return cmp.Or(cmp.Compare(m[a], m[b]), a.Compare(b)) })
	v.best = best[:min(len(best), maxBestNodes)]
	return m
}

// NodesUp is how many relay nodes are connected.
func (s *Server) NodesUp() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.nodes)
}

// delegate asks node n to serve the relay session of nonce. It returns the
// address the peers bind to.
func (s *Server) delegate(n *relayNode, sess *nodeSession, nonce []byte) (netip.AddrPort, error) {
	if _, err := rand.Read(sess.sid[:]); err != nil {
		return netip.AddrPort{}, err
	}
	sess.node = n
	sess.start, sess.heard = time.Now(), time.Now()
	s.mu.Lock()
	switch {
	case n.gone:
		s.mu.Unlock()
		return netip.AddrPort{}, errors.New("the node is gone")
	case len(n.sessions) >= n.max:
		s.mu.Unlock()
		return netip.AddrPort{}, errors.New("the node is full")
	}
	n.sessions[sess.sid] = sess
	s.mu.Unlock()
	forget := func() {
		s.mu.Lock()
		if n.sessions[sess.sid] == sess {
			delete(n.sessions, sess.sid)
		}
		s.mu.Unlock()
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(nodeAckTimeout.Load()))
	defer cancel()
	addr, err := func() (netip.AddrPort, error) {
		st, err := n.c.q.OpenStreamSync(ctx)
		if err != nil {
			return netip.AddrPort{}, err
		}
		defer st.Close()
		defer st.CancelRead(0)
		st.SetDeadline(time.Now().Add(time.Duration(nodeAckTimeout.Load())))
		idle := s.cfg.Relay.Idle
		if err := writeMsg(st, request{T: "node-relay", V: protoVersion, SID: sess.sid[:], RelayKey: nat.RelayKey(nonce),
			Rate: sess.rate, IdleMS: idle.Milliseconds()}); err != nil {
			return netip.AddrPort{}, err
		}
		var resp response
		if err := readMsg(st, &resp); err != nil {
			return netip.AddrPort{}, err
		}
		if err := resp.err(); err != nil {
			return netip.AddrPort{}, err
		}
		if resp.RelayPort <= 0 || resp.RelayPort > 65535 {
			return netip.AddrPort{}, errors.New("malformed answer")
		}
		return netip.AddrPortFrom(n.addr().Addr(), uint16(resp.RelayPort)), nil
	}()
	if err != nil {
		forget()
		return netip.AddrPort{}, err
	}
	return addr, nil
}

// endNodeSession ends the accounting of a node session, once.
func (s *Server) endNodeSession(sess *nodeSession, why string) {
	s.mu.Lock()
	n := sess.node
	if n.sessions[sess.sid] != sess {
		s.mu.Unlock()
		return
	}
	delete(n.sessions, sess.sid)
	bytes := sess.bytes
	s.mu.Unlock()
	sess.release()
	d := time.Since(sess.start)
	s.log.Info("relay session ended", "node", n.name, "client", sess.client, "host", sess.host,
		"duration", d.Round(time.Second), "bytes", bytes, "why", why)
	relayEnded(s, sess.clientKey, sess.hostKey, bytes, d) // extend.go
}

// countLocked takes a node's word that sess relayed total bytes so far,
// and returns how many of them are new. A node is held to what the
// session's rate allows since the session began, twice over, and a
// megabyte: a node that miscounts cannot run the budget out. s.mu must be
// held.
//
// The bound is on the session's whole count. It used to be on each
// report, and a megabyte was allowed every time: a report may name the
// same session many times, so a node could have a session count for a
// hundred megabytes a report, and the month's budget was gone in minutes
// (audit, 2026-12).
func (sess *nodeSession) countLocked(total int64, now time.Time) int64 {
	allowed := int64(sess.rate)*2*(now.Sub(sess.start).Milliseconds()+1000)/1000 + 1<<20
	delta := min(max(total-sess.bytes, 0), max(allowed-sess.bytes, 0))
	sess.bytes += delta
	sess.heard = now
	return delta
}

// nodeUsage is one session's entry in a node's usage report: the bytes it
// relayed so far, and whether it has ended.
type nodeUsage struct {
	SID   []byte `json:"sid"`
	Bytes int64  `json:"bytes"`
	End   bool   `json:"end,omitempty"`
}

type nodeUsageReport struct {
	Usage []nodeUsage `json:"usage"`
	// Last marks the last part of a node-resume report.
	Last bool `json:"last,omitempty"`
}

// handleNodeUsage counts what a node reports its sessions relayed. Bytes
// count towards the monthly budget and the running totals as the server's
// own relay's do; a node is held to what its sessions' rates allow.
func (s *Server) handleNodeUsage(c *serverConn, st *quic.Stream, fail failFunc) {
	n := c.node.Load()
	var rep nodeUsageReport
	if err := readMsgN(st, &rep, maxNodeMsg); err != nil {
		return
	}
	if len(rep.Usage) > maxNodeUsage {
		fail(CodeBadRequest, "too many entries", 0)
		return
	}
	now := time.Now()
	var ended []*nodeSession
	var metered int64
	s.mu.Lock()
	for _, u := range rep.Usage {
		if len(u.SID) != nodeSIDSize {
			continue
		}
		sess := n.sessions[[nodeSIDSize]byte(u.SID)]
		if sess == nil {
			continue // not a session of this node (any more)
		}
		d := sess.countLocked(u.Bytes, now)
		s.nodeStatLocked(n.key, now).bytes += d
		metered += d
		if u.End {
			ended = append(ended, sess)
		}
	}
	s.mu.Unlock()
	if metered > 0 {
		s.meterRelayN(metered)
	}
	for _, sess := range ended {
		s.endNodeSession(sess, "ended")
	}
	writeMsg(st, response{OK: true})
}

// nodeHousekeeping keeps the node list current, sends away nodes no longer
// in it, and ends sessions whose node stopped reporting them.
func (s *Server) nodeHousekeeping(ctx context.Context) {
	t := time.NewTicker(denyPollEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := s.ReloadRelayNodes(false); err != nil {
			s.log.Error("relay node list not reloaded; the previous one stays in force", "err", err)
		}
		s.expireNodeSessions(time.Now())
	}
}

// ReloadRelayNodes re-reads the --relay-nodes file (if it changed, or
// always with force) and disconnects the nodes it no longer lists, and
// those whose pinned address changed, which then connect again under the
// new one.
func (s *Server) ReloadRelayNodes(force bool) error {
	changed, err := s.nodeFile.reload(force)
	if err != nil || !changed {
		return err
	}
	l := s.nodeFile.list()
	s.mu.Lock()
	var drop, moved []*relayNode
	for k, n := range s.nodes {
		if _, ok := l.name(k[:]); !ok {
			n.dropped = true
			drop = append(drop, n)
		} else if pin, _ := l.pinned(k); pin != n.pin {
			moved = append(moved, n)
		}
	}
	for k := range s.nodeStats {
		if _, ok := l.name(k[:]); !ok {
			delete(s.nodeStats, k)
		}
	}
	// What is held for a node no longer listed ends now.
	var ended []*nodeSession
	for k, held := range s.orphans {
		if _, ok := l.name(k[:]); !ok {
			for _, o := range held {
				for _, sess := range o.sessions {
					ended = append(ended, sess)
				}
			}
			delete(s.orphans, k)
		}
	}
	s.mu.Unlock()
	for _, sess := range ended {
		s.endNodeSession(sess, "the relay node is no longer allowed")
	}
	for _, n := range drop {
		s.log.Info("relay node removed from the --relay-nodes list; disconnecting it", "node", n.name)
		n.c.q.CloseWithError(closeNormal, "this relay node is no longer allowed")
	}
	for _, n := range moved {
		s.log.Info("relay node's address in the --relay-nodes list changed; disconnecting it to connect again under the new one", "node", n.name)
		n.c.q.CloseWithError(closeNormal, "this relay node's address changed")
	}
	return nil
}

func (s *Server) expireNodeSessions(now time.Time) {
	quiet := nodeQuiet()
	s.mu.Lock()
	var stale []*nodeSession
	for _, n := range s.nodes {
		for _, sess := range n.sessions {
			if now.Sub(sess.heard) > quiet {
				stale = append(stale, sess)
			}
		}
	}
	s.mu.Unlock()
	for _, sess := range stale {
		s.endNodeSession(sess, "the relay node stopped reporting it")
	}
}

// nodeSessionCountLocked is how many sessions the nodes relay now, those
// held for nodes that lost their connection included. s.mu must be held.
func (s *Server) nodeSessionCountLocked() int {
	total := 0
	for _, n := range s.nodes {
		total += len(n.sessions)
	}
	for _, held := range s.orphans {
		for _, o := range held {
			total += len(o.sessions)
		}
	}
	return total
}

// ---- choosing a relay ---------------------------------------------------

// rttOf is the round trip of a QUIC connection in milliseconds, or -1.
func rttOf(q *quic.Conn) int {
	if q == nil {
		return -1
	}
	d := q.ConnectionStats().MinRTT
	if d <= 0 {
		return -1
	}
	return int(max(d.Milliseconds(), 1))
}

// parseRTTs reads what a peer reports of its round trips to the nodes:
// at most maxNodes entries, each a well-formed address once, with a round
// trip clamped to maxRTTms. Which of them name a node is decided later.
func parseRTTs(in []NodeRTT) map[netip.AddrPort]int {
	if len(in) == 0 {
		return nil
	}
	out := map[netip.AddrPort]int{}
	for _, r := range in {
		if len(out) == maxNodes {
			break
		}
		if len(r.Node) > maxCandidateLn {
			continue
		}
		ap, err := netip.ParseAddrPort(r.Node)
		if err != nil {
			continue
		}
		ap = netip.AddrPortFrom(ap.Addr().Unmap().WithZone(""), ap.Port())
		if _, dup := out[ap]; dup {
			continue
		}
		out[ap] = min(max(r.MS, 0), maxRTTms)
	}
	return out
}

// Values of relayCand.c and .h besides a round trip.
const (
	rttNotMeasured = -1 // the peer measured no node, or was not listed this one
	rttUnreachable = -2 // the peer measured others, but this one did not answer it
)

// relayCand is a node as a candidate for one session: the client's and the
// host's round trips to it in milliseconds (or rttNotMeasured or
// rttUnreachable), and how many sessions it serves.
type relayCand struct {
	c, h, load int
}

// orderRelays decides in which order to try the relays for a session: -1
// for the server's own relay (if own), otherwise an index into nodes.
// selfSum is the two peers' summed round trips to the server, or -1.
//
//   - Nodes both peers measured, by the sum of their round trips, come
//     before the server where they are nearer by more than nodeMargin;
//   - then the server, then the other nodes both measured;
//   - then nodes one peer measured while the other measured none (an old
//     or a bridged peer, or one without a socket to measure from), by that
//     round trip; then nodes neither measured, the least busy first;
//   - and last nodes a peer measured others but not these, which it may
//     not be able to reach.
func orderRelays(own bool, selfSum int, nodes []relayCand) []int {
	var both, one, none, unreachable []int
	for i, n := range nodes {
		switch {
		case n.c == rttUnreachable || n.h == rttUnreachable:
			unreachable = append(unreachable, i)
		case n.c >= 0 && n.h >= 0:
			both = append(both, i)
		case n.c >= 0 || n.h >= 0:
			one = append(one, i)
		default:
			none = append(none, i)
		}
	}
	sum := func(i int) int { return nodes[i].c + nodes[i].h }
	known := func(i int) int { return max(nodes[i].c, nodes[i].h) }
	by := func(key func(int) int) func(a, b int) int {
		return func(a, b int) int {
			return cmp.Or(cmp.Compare(key(a), key(b)), cmp.Compare(nodes[a].load, nodes[b].load), cmp.Compare(a, b))
		}
	}
	slices.SortFunc(both, by(sum))
	slices.SortFunc(one, by(known))
	slices.SortFunc(none, by(func(int) int { return 0 }))
	slices.SortFunc(unreachable, by(func(int) int { return 0 }))
	var out []int
	rest := both
	if own {
		nearer := 0
		if selfSum >= 0 {
			for nearer < len(both) && sum(both[nearer])+nodeMargin < selfSum {
				nearer++
			}
		}
		out = append(out, both[:nearer]...)
		out = append(out, -1)
		rest = both[nearer:]
	}
	out = append(out, rest...)
	out = append(out, one...)
	out = append(out, none...)
	return append(out, unreachable...)
}

// relayOrder lists the relays to try for a session between c and host, in
// order: nil is the server's own relay. capable says both peers can use a
// relay that is not on the server; clientRTT and hostRTT are what they
// reported (parseRTTs), keyed by node address. measured says, for each,
// whether both peers measured their round trips to it.
func (s *Server) relayOrder(c, host *serverConn, capable bool, clientRTT, hostRTT map[netip.AddrPort]int) (order []*relayNode, measured []bool) {
	own := !s.cfg.Relay.NodesOnly
	if !capable || s.nodeFile == nil {
		if own {
			return []*relayNode{nil}, []bool{false}
		}
		return nil, nil
	}
	s.mu.Lock()
	var nodes []*relayNode
	var cands []relayCand
	for _, n := range s.upNodesLocked() {
		if len(n.sessions) >= n.max {
			continue
		}
		// Only a node listed to both: a peer takes a relay only at a
		// node it heard of (Client.relayAt).
		a := n.addr()
		if _, ok := c.nodeView.knows(a); !ok {
			continue
		}
		if _, ok := host.nodeView.knows(a); !ok {
			continue
		}
		nodes = append(nodes, n)
		cands = append(cands, relayCand{c: lookupRTT(clientRTT, a), h: lookupRTT(hostRTT, a), load: len(n.sessions)})
	}
	s.mu.Unlock()
	selfSum := -1
	if a, b := rttOf(c.q), rttOf(host.q); a >= 0 && b >= 0 {
		selfSum = a + b
	}
	for _, i := range orderRelays(own, selfSum, cands) {
		if i < 0 {
			order, measured = append(order, nil), append(measured, false)
		} else {
			order, measured = append(order, nodes[i]), append(measured, cands[i].c >= 0 && cands[i].h >= 0)
		}
	}
	return order, measured
}

// lookupRTT is a peer's round trip to the node at a, from its rttView.
func lookupRTT(m map[netip.AddrPort]int, a netip.AddrPort) int {
	if v, ok := m[a]; ok {
		return v
	}
	return rttNotMeasured
}
