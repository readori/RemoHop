package hostd

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"net"
	"sync"

	"github.com/readori/RemoHop/internal/quic-go"
	"github.com/readori/RemoHop/internal/wire"
)

// The two ends of a front channel (front.go) in a test's hands, to say what
// a real end says only in a narrow moment.

// FrontOffer is an offer as the serving host receives it.
type FrontOffer struct {
	Password string
	Gen      uint64
	TOTP     bool
}

// FrontLent is the serving host's answer to an offer.
type FrontLent struct {
	OK         bool
	ID, Reason string
}

// FakeFront is a front end: it attaches to the serving host on a directory
// and says what the test makes it say.
type FakeFront struct {
	// Lent receives the serving host's answer to each offer.
	Lent chan FrontLent

	link *frontLink
	tr   *quic.Transport
	ln   *quic.Listener
	mu   sync.Mutex
	code func(string) bool
}

// AttachFakeFront attaches a front end to the serving host on dir.
func AttachFakeFront(dir string) (*FakeFront, error) {
	c, err := dialFront(dir)
	if err != nil {
		return nil, err
	}
	conf, err := frontTLS(true)
	if err != nil {
		c.Close()
		return nil, err
	}
	link := newFrontLink(c)
	f := &FakeFront{Lent: make(chan FrontLent, 16), link: link, tr: &quic.Transport{Conn: frontPackets{link}}}
	if f.ln, err = f.tr.Listen(conf, frontQUIC()); err != nil {
		link.close()
		return nil, err
	}
	go link.read(func(m frontMsg) {
		switch {
		case m.Lent != nil:
			f.Lent <- FrontLent{m.Lent.OK, m.Lent.ID, m.Lent.Reason}
		case m.Code != nil:
			f.mu.Lock()
			check := f.code
			f.mu.Unlock()
			n, code := m.Code.N, m.Code.Code
			go link.send(frontMsg{Code: &frontCode{N: n, OK: check != nil && check(code)}})
		}
	})
	return f, nil
}

// Offer offers the serving host a password under a number.
func (f *FakeFront) Offer(password string, gen uint64, totp bool) error {
	return f.link.send(frontMsg{Offer: &frontOffer{Password: password, Gen: gen, TOTP: totp, Wait: 5}})
}

// CheckCodes sets what this front end says of a two-step code.
func (f *FakeFront) CheckCodes(check func(code string) bool) {
	f.mu.Lock()
	f.code = check
	f.mu.Unlock()
}

// Next waits for a client the serving host hands over, answers it with ok
// and returns the number of the offer the client is said to have proven.
func (f *FakeFront) Next(ctx context.Context, ok bool) (gen uint64, err error) {
	q, err := f.ln.Accept(ctx)
	if err != nil {
		return 0, err
	}
	s, err := q.AcceptStream(ctx)
	if err != nil {
		return 0, err
	}
	var m frontLogin
	if err := wire.ReadJSONLimit(s, &m, 4096); err != nil {
		return 0, err
	}
	err = wire.WriteJSON(s, frontVerdict{OK: ok})
	s.Close()
	return m.Gen, err
}

func (f *FakeFront) Close() {
	f.link.close()
	f.ln.Close()
	f.tr.Close()
}

// FakeServing is a serving host's front channel: it takes one front end and
// hands it the clients the test makes up.
type FakeServing struct {
	// Offers receives each offer of the front end.
	Offers chan FrontOffer

	ln   net.Listener
	conf *tls.Config
	mu   sync.Mutex
	link *frontLink
	tr   *quic.Transport
}

// ListenFakeServing opens the front channel of a serving host on dir, and
// accepts every offer made on it.
func ListenFakeServing(dir, id string) (*FakeServing, error) {
	ln, err := listenFront(dir)
	if err != nil {
		return nil, err
	}
	conf, err := frontTLS(false)
	if err != nil {
		ln.Close()
		return nil, err
	}
	v := &FakeServing{Offers: make(chan FrontOffer, 16), ln: ln, conf: conf}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			link := newFrontLink(c)
			v.mu.Lock()
			v.link, v.tr = link, &quic.Transport{Conn: frontPackets{link}}
			v.mu.Unlock()
			link.read(func(m frontMsg) {
				if m.Offer != nil {
					link.send(frontMsg{Lent: &frontLent{OK: m.Offer.Password != "", ID: id}})
					v.Offers <- FrontOffer{m.Offer.Password, m.Offer.Gen, m.Offer.TOTP}
				}
			})
		}
	}()
	return v, nil
}

// HandOver hands the front end a client with key that is said to have
// proven the offer numbered gen, and returns the front end's verdict. The
// client is gone when ctx ends.
func (v *FakeServing) HandOver(ctx context.Context, key ed25519.PublicKey, gen uint64, totp bool) (ok bool, code string, err error) {
	v.mu.Lock()
	tr := v.tr
	v.mu.Unlock()
	q, err := tr.Dial(ctx, frontAddr{}, v.conf, frontQUIC())
	if err != nil {
		return false, "", err
	}
	context.AfterFunc(ctx, func() { q.CloseWithError(0, "") })
	s, err := q.OpenStreamSync(ctx)
	if err != nil {
		return false, "", err
	}
	defer s.Close()
	context.AfterFunc(ctx, func() { s.CancelRead(0) })
	if err := wire.WriteJSON(s, frontLogin{Key: key, Name: "a client", From: "127.0.0.1:4242", Path: "lan", Gen: gen, TOTP: totp}); err != nil {
		return false, "", err
	}
	var verdict frontVerdict
	if err := wire.ReadJSONLimit(s, &verdict, 1024); err != nil {
		return false, "", err
	}
	return verdict.OK, verdict.Code, nil
}

func (v *FakeServing) Close() {
	v.ln.Close()
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.link != nil {
		v.link.close()
		v.tr.Close()
	}
}
