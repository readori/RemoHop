package signal

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/wsdgram"
)

// # Finding the websocket bridge
//
// A network that lets no UDP out is exactly where nobody can look up how to
// configure the bridge, and a machine set up the usual way knows only the
// server's address: the desktop app's first-run choice, `remohop config set
// signal HOST`. So a peer that has no bridge configured for its server
// (signal-ws, REMOHOP_SIGNAL_WS, or the build's default) finds one by
// itself, in this order:
//
//   - the URL the server announced the last time this machine reached it
//     over UDP (`remohop signal --ws-url`, the "ws" field of its answers),
//     remembered per server in the configuration directory. A laptop that
//     was ever online somewhere else knows its server's bridge when it
//     opens in the office;
//   - the conventional place: wss://HOST/remohop/v1/udp, on port 443 of
//     the server's own name. A machine that has only ever been in the
//     office gets there if the operator serves the bridge at that name.
//
// What a server may announce is narrow (wsdgram.Advertised): a peer goes
// there on the server's word. What travels through a bridge found this way
// is what travels through a configured one: QUIC to the rendezvous server,
// whose key the peer pins if it has a pin, and end-to-end encrypted
// sessions. A wrong or hostile URL can refuse service, as a hostile
// server can anyway, and nothing else.
//
// REMOHOP_TRANSPORT=udp (or signal-transport udp) turns the bridge off
// altogether, found or configured.

const (
	bridgesFile = "bridges.json"
	maxBridges  = 16
)

var (
	bridgesMu sync.Mutex
	// bridgesMem holds what callers without a configuration directory
	// learned, for the life of the process.
	bridgesMem = map[string]string{}
)

func bridgeKey(server string) string { return strings.ToLower(strings.TrimSpace(server)) }

func readBridges(dir string) map[string]string {
	if dir == "" {
		return bridgesMem
	}
	m := map[string]string{}
	if b, err := config.ReadFile(filepath.Join(dir, bridgesFile)); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

// AnnouncedBridge is the bridge URL that server (as configured: HOST or
// HOST:PORT) announced when it was last reached over UDP, or "". dir is
// the configuration directory, or "" for what this process learned.
func AnnouncedBridge(dir, server string) string {
	if server == "" {
		return ""
	}
	bridgesMu.Lock()
	defer bridgesMu.Unlock()
	u, err := wsdgram.Advertised(readBridges(dir)[bridgeKey(server)])
	if err != nil {
		return ""
	}
	return u
}

// noteBridge remembers what server announced: url, or "" for a server that
// announces no bridge (any more). Anything but a URL a server may announce
// counts as none. Failures to write are ignored; the bridge can still be
// configured by hand.
func noteBridge(dir, server, url string) {
	if server == "" {
		return
	}
	if url != "" {
		var err error
		if url, err = wsdgram.Advertised(url); err != nil {
			url = ""
		}
	}
	bridgesMu.Lock()
	defer bridgesMu.Unlock()
	m := readBridges(dir)
	key := bridgeKey(server)
	if m[key] == url {
		return
	}
	if url == "" {
		delete(m, key)
	} else {
		for k := range m {
			if len(m) < maxBridges {
				break
			}
			delete(m, k)
		}
		m[key] = url
	}
	if dir == "" {
		return
	}
	if b, err := json.Marshal(m); err == nil {
		config.WriteFileAtomic(filepath.Join(dir, bridgesFile), b, 0o600)
	}
}

// findBridge fills opts.WS for a server that has no bridge configured:
// the one it announced, else the conventional one (see above). WSFound
// says which.
func findBridge(opts *Options, dir, addr string) {
	if opts.WS != "" || addr == "" || opts.Transport == TransportUDP {
		return
	}
	if u := AnnouncedBridge(dir, addr); u != "" {
		opts.WS, opts.WSFound = u, BridgeAnnounced
		return
	}
	if host, _, err := SplitAddr(addr); err == nil {
		if u := wsdgram.ForHost(host); u != "" {
			opts.WS, opts.WSFound = u, BridgeGuessed
		}
	}
}
