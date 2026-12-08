package desktop

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
)

// talkHost runs a real host (feature switches, approvals, grants, the
// audit log) on loopback with its own config directory, collecting its
// notices.
type talkHost struct {
	h   *hostd.Host
	dir string

	mu      sync.Mutex
	notices []hostd.Notice
	asked   chan hostd.Approval
}

func newTalkHost(t *testing.T) *talkHost {
	t.Helper()
	th := &talkHost{dir: t.TempDir(), asked: make(chan hostd.Approval, 4)}
	t.Setenv("REMOHOP_CONFIG_DIR", th.dir)
	h, err := hostd.New(hostd.Config{Dir: th.dir, Listen: "127.0.0.1:0", Locals: func() []netip.Addr { return nil }, Control: true,
		OnApproval: func(a hostd.Approval) { th.asked <- a },
		OnNotice: func(n hostd.Notice) {
			th.mu.Lock()
			th.notices = append(th.notices, n)
			th.mu.Unlock()
		}})
	if err != nil {
		t.Fatal(err)
	}
	th.h = h
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := hostd.ControlSessions(th.dir); err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	return th
}

func (th *talkHost) dial(t *testing.T, o dial.Options) *peer.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if o.Dir == "" {
		o.Dir = t.TempDir()
	}
	o.Locals = func() []netip.Addr { return nil }
	conn, err := dial.Dial(ctx, th.h.Addr().String(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func (th *talkHost) login(t *testing.T) *peer.Conn {
	return th.dial(t, dial.Options{Password: th.h.Password()})
}

// grantLogin logs in with a grant that allows allow.
func (th *talkHost) grantLogin(t *testing.T, name string, allow ...string) *peer.Conn {
	t.Helper()
	_, code, err := hostd.IssueGrant(th.dir, hostd.GrantRequest{Name: name, For: time.Hour, Allow: allow})
	if err != nil {
		t.Fatal(err)
	}
	clientDir := t.TempDir()
	store, err := dial.OpenStore(clientDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := dial.Redeem(store, th.h.Addr().String(), code, ""); err != nil {
		t.Fatal(err)
	}
	return th.dial(t, dial.Options{Dir: clientDir})
}

func (th *talkHost) audit(t *testing.T) []hostd.AuditEntry {
	t.Helper()
	f, err := os.Open(filepath.Join(th.dir, hostd.AuditFile))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []hostd.AuditEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e hostd.AuditEntry
		if json.Unmarshal(sc.Bytes(), &e) == nil && strings.HasPrefix(e.Event, "talk") {
			out = append(out, e)
		}
	}
	return out
}

// hostdSet changes the host's config file, as `remohop config` does.
func hostdSet(key, value string) error { return config.Set(key, value) }

// talkInput switches the host's input feature.
func talkInput(t *testing.T, on bool) {
	t.Helper()
	v := "off"
	if on {
		v = "on"
	}
	if err := hostdSet(hostd.FeatureSetting(perm.Input), v); err != nil {
		t.Fatal(err)
	}
}

func talkCode(err error) string {
	if e, ok := errors.AsType[*TalkError](err); ok {
		return e.Code
	}
	return ""
}

func talkCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// A session that may control the host talks: the host writes talk-start
// and talk-end to its audit log with who it was, tells its front end
// while it lasts, and plays the sound.
func TestTalkHostAuditAndNotice(t *testing.T) {
	pkts := opusTone(t, "500", "1")
	path := fileTalkOutput(t)
	th := newTalkHost(t)
	conn := th.login(t)
	ts, err := OpenTalk(talkCtx(t), conn, TalkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	th.mu.Lock()
	started := append([]hostd.Notice(nil), th.notices...)
	th.mu.Unlock()
	if len(started) != 1 || started[0].Kind != hostd.NoticeTalk || !started[0].On || started[0].Who == "" || started[0].Session == 0 {
		t.Fatalf("notices while talking: %+v", started)
	}
	sendPaced(t, ts, pkts)
	ts.Close()
	waitTalkers(t)
	th.mu.Lock()
	notices := append([]hostd.Notice(nil), th.notices...)
	th.mu.Unlock()
	if len(notices) != 2 || notices[1].On || notices[1].Who != started[0].Who {
		t.Fatalf("notices after the talk: %+v", notices)
	}
	es := th.audit(t)
	if len(es) != 2 || es[0].Event != "talk-start" || es[1].Event != "talk-end" {
		t.Fatalf("audit entries %+v", es)
	}
	if es[0].Fields["identity"] == "" || es[0].Fields["output"] != "test file" || es[0].Fields["auth"] == "" {
		t.Fatalf("talk-start does not say who and where: %+v", es[0].Fields)
	}
	if es[1].Fields["identity"] != es[0].Fields["identity"] || es[1].Fields["seconds"] == "" || es[1].Fields["packets"] == "0" {
		t.Fatalf("talk-end: %+v", es[1].Fields)
	}
	if len(readF32(t, path)) < 40000 {
		t.Fatal("the host played (next to) nothing")
	}
}

// Talking is input: refused with input off, and a talk in progress ends,
// saying why, when the owner switches input off.
func TestTalkHostInputOff(t *testing.T) {
	pkts := opusTone(t, "500", "1")
	fileTalkOutput(t)
	th := newTalkHost(t)
	conn := th.login(t)
	talkInput(t, false)
	if _, err := OpenTalk(talkCtx(t), conn, TalkOptions{}); talkCode(err) != TalkNoControl || !strings.Contains(err.Error(), "input") {
		t.Fatalf("talk with input off: %v", err)
	}
	talkInput(t, true)
	ts, err := OpenTalk(talkCtx(t), conn, TalkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for _, p := range append(pkts, pkts...) {
			if ts.Send(p) != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	time.Sleep(200 * time.Millisecond)
	talkInput(t, false)
	select {
	case <-ts.Done():
		if talkCode(ts.Err()) != TalkNoControl {
			t.Fatalf("withdrawn: %v", ts.Err())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the talk went on after input was switched off")
	}
	waitTalkers(t)
	if es := th.audit(t); len(es) != 2 || es[1].Event != "talk-end" {
		t.Fatalf("audit entries %+v", es)
	}
}

// A session the owner admitted to view only, and a grant without input,
// may not talk; a grant with desktop (screen and input) may.
func TestTalkHostViewOnlyAndGrants(t *testing.T) {
	opusTone(t, "500", "0.1")
	fileTalkOutput(t)
	th := newTalkHost(t)
	if err := hostdSet(hostd.SettingAsk, "on"); err != nil {
		t.Fatal(err)
	}
	go func() { th.h.DecideWith((<-th.asked).N, true, []perm.Feature{perm.Screen}) }()
	view := th.login(t)
	if _, err := OpenTalk(talkCtx(t), view, TalkOptions{}); talkCode(err) != TalkNoControl {
		t.Fatalf("view-only session: %v", err)
	}
	if err := hostdSet(hostd.SettingAsk, "off"); err != nil {
		t.Fatal(err)
	}

	screen := th.grantLogin(t, "watcher", "screen")
	if _, err := OpenTalk(talkCtx(t), screen, TalkOptions{}); talkCode(err) != TalkNoControl {
		t.Fatalf("grant without input: %v", err)
	}
	driver := th.grantLogin(t, "driver", "desktop")
	ts, err := OpenTalk(talkCtx(t), driver, TalkOptions{})
	if err != nil {
		t.Fatalf("grant with desktop: %v", err)
	}
	ts.Close()
	waitTalkers(t)
	if es := th.audit(t); len(es) != 2 || es[0].Fields["grant"] != "driver" {
		t.Fatalf("audit entries %+v", es)
	}
}
