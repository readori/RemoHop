package main

import (
	"crypto/hmac"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/readori/RemoHop/tools/hiddongle/proto"
	"tinygo.org/x/bluetooth"
)

// The control service and its characteristics (docs/design/hid-dongle.md,
// "GATT services").
var (
	serviceUUID = mustUUID("52480001-5d3c-4b8e-9f21-6c0d4e5a8b10")
	inputUUID   = mustUUID("52480002-5d3c-4b8e-9f21-6c0d4e5a8b10")
	eventUUID   = mustUUID("52480003-5d3c-4b8e-9f21-6c0d4e5a8b10")
)

func mustUUID(s string) bluetooth.UUID {
	u, err := bluetooth.ParseUUID(s)
	if err != nil {
		panic(err)
	}
	return u
}

// session is one connection to a dongle's control service.
type session struct {
	dev     bluetooth.Device
	input   bluetooth.DeviceCharacteristic
	event   bluetooth.DeviceCharacteristic
	events  chan any
	mtu     int
	nextSeq uint16
	// Flow control: the last ack and its credits.
	ackSeq  uint16
	credits int
	acked   bool
	errs    []error
	verbose bool
	// withResponse makes every write a write request instead of a command.
	withResponse bool
}

func findDongle(adapter *bluetooth.Adapter, addr string, timeout time.Duration) (bluetooth.ScanResult, error) {
	found := make(chan bluetooth.ScanResult, 1)
	go func() {
		err := adapter.Scan(func(a *bluetooth.Adapter, r bluetooth.ScanResult) {
			if !isDongle(r, addr) {
				return
			}
			select {
			case found <- r:
			default:
			}
			a.StopScan()
		})
		if err != nil {
			log.Printf("scan: %v", err)
		}
	}()
	select {
	case r := <-found:
		return r, nil
	case <-time.After(timeout):
		adapter.StopScan()
		return bluetooth.ScanResult{}, errors.New("no RemoHop dongle found: is it powered and within range? (see -addr)")
	}
}

func isDongle(r bluetooth.ScanResult, addr string) bool {
	if addr != "" {
		return strings.EqualFold(r.Address.String(), addr)
	}
	return r.HasServiceUUID(serviceUUID) || strings.HasPrefix(r.LocalName(), "RemoHop ")
}

func connect(adapter *bluetooth.Adapter, addr string, verbose bool) (*session, error) {
	r, err := findDongle(adapter, addr, 15*time.Second)
	if err != nil {
		return nil, err
	}
	if verbose {
		log.Printf("found %s (%s), RSSI %d", r.LocalName(), r.Address.String(), r.RSSI)
	}
	dev, err := adapter.Connect(r.Address, bluetooth.ConnectionParams{})
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	s := &session{dev: dev, events: make(chan any, 256), verbose: verbose}
	svcs, err := dev.DiscoverServices([]bluetooth.UUID{serviceUUID})
	if err != nil || len(svcs) == 0 {
		dev.Disconnect()
		return nil, fmt.Errorf("the control service is missing: %v", err)
	}
	chars, err := svcs[0].DiscoverCharacteristics([]bluetooth.UUID{inputUUID, eventUUID})
	if err != nil || len(chars) != 2 {
		dev.Disconnect()
		return nil, fmt.Errorf("the control service's characteristics are missing: %v", err)
	}
	for _, c := range chars {
		switch c.UUID() {
		case inputUUID:
			s.input = c
		case eventUUID:
			s.event = c
		}
	}
	s.mtu = 23
	if m, err := s.input.GetMTU(); err == nil && m > 23 {
		s.mtu = int(m)
	}
	if verbose {
		log.Printf("connected, MTU %d", s.mtu)
	}
	if err := s.event.EnableNotifications(s.onEvent); err != nil {
		dev.Disconnect()
		return nil, fmt.Errorf("subscribing to events: %w", err)
	}
	return s, nil
}

func (s *session) close() { s.dev.Disconnect() }

func (s *session) onEvent(buf []byte) {
	if s.verbose {
		log.Printf("<- %s", proto.Describe(buf))
	}
	f, err := proto.Decode(buf)
	if err != nil {
		log.Printf("bad event frame %x: %v", buf, err)
		return
	}
	for _, r := range f.Records {
		ev, err := proto.ParseEvent(r)
		if err != nil {
			log.Print(err)
			continue
		}
		select {
		case s.events <- ev:
		default:
			log.Print("event queue full; dropping an event")
		}
	}
}

// maxPayload is the room for records in one frame.
func (s *session) maxPayload() int {
	n := min(s.mtu-3, proto.HeaderLen+255) - proto.HeaderLen
	return max(n, 17)
}

func (s *session) write(records []proto.Record, withResponse bool) error {
	f := proto.Frame{Seq: s.nextSeq, Records: records}
	b := f.Encode()
	s.nextSeq++
	if s.verbose {
		log.Printf("-> %s", proto.Describe(b))
	}
	var err error
	if withResponse || s.withResponse {
		_, err = s.input.Write(b)
	} else {
		_, err = s.input.WriteWithoutResponse(b)
	}
	return err
}

// wait returns the next event of type T, handling acks and errors that
// arrive first.
func wait[T any](s *session, timeout time.Duration) (T, error) {
	var zero T
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-s.events:
			if t, ok := ev.(T); ok {
				return t, nil
			}
			s.handle(ev)
		case <-deadline:
			return zero, fmt.Errorf("no %T from the dongle within %v", zero, timeout)
		}
	}
}

func (s *session) handle(ev any) {
	switch e := ev.(type) {
	case *proto.Ack:
		s.ackSeq, s.credits, s.acked = e.Seq, int(e.Credits), true
	case *proto.Error:
		s.errs = append(s.errs, e)
		log.Print(e)
	}
}

// challenge sends hello and returns the dongle's challenge with the nonce
// that went with it.
func (s *session) challenge() (*proto.Challenge, [proto.NonceLen]byte, error) {
	var nonce [proto.NonceLen]byte
	rand.Read(nonce[:])
	if err := s.write([]proto.Record{proto.Hello(nonce)}, true); err != nil {
		return nil, nonce, fmt.Errorf("hello: %w (on Linux, pair the dongle first: see the README)", err)
	}
	c, err := wait[*proto.Challenge](s, 5*time.Second)
	return c, nonce, err
}

func (s *session) auth(key [proto.KeyLen]byte) error {
	c, appNonce, err := s.challenge()
	if err != nil {
		return err
	}
	if c.State&proto.StateClaimed == 0 {
		return errors.New("the dongle has no key yet: put it in pairing mode and run claim")
	}
	if err := s.write([]proto.Record{proto.Auth(proto.AppProof(key, c.Nonce, appNonce))}, true); err != nil {
		return err
	}
	res, err := wait[*proto.AuthResult](s, 5*time.Second)
	if err != nil {
		return err
	}
	if !res.OK {
		return errors.New("the dongle refused the key: it was claimed with another one (claim again in pairing mode)")
	}
	if want := proto.DongleProof(key, c.Nonce, appNonce); !hmac.Equal(res.Proof[:], want[:]) {
		return errors.New("the dongle's proof is wrong: this is not the dongle the key belongs to")
	}
	// The first ack gives the credits; frame numbers start again at 0.
	ack, err := wait[*proto.Ack](s, 5*time.Second)
	if err != nil {
		return err
	}
	s.handle(ack)
	s.nextSeq = 0
	return nil
}

func (s *session) claim(key [proto.KeyLen]byte) error {
	if err := s.write([]proto.Record{proto.Claim(key)}, true); err != nil {
		return err
	}
	for {
		ev, err := wait[any](s, 5*time.Second)
		if err != nil {
			return err
		}
		switch e := ev.(type) {
		case proto.ClaimResult:
			if !e {
				return errors.New("the dongle could not store the key")
			}
			return nil
		case *proto.Error:
			return e
		}
	}
}

// inFlight is the number of frames sent and not yet acknowledged.
func (s *session) inFlight() int {
	return int(uint16(s.nextSeq - 1 - s.ackSeq))
}

// send packs records into frames and writes them, waiting for credit.
func (s *session) send(records ...proto.Record) error {
	var batch []proto.Record
	size := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		for s.inFlight() >= s.credits {
			ev, err := wait[any](s, 10*time.Second)
			if err != nil {
				return fmt.Errorf("waiting for credit: %w", err)
			}
			s.handle(ev)
		}
		err := s.write(batch, false)
		batch, size = nil, 0
		return err
	}
	for _, r := range records {
		n := 2 + len(r.Data)
		if n > s.maxPayload() {
			return fmt.Errorf("record of %d bytes does not fit the MTU", n)
		}
		if size+n > s.maxPayload() {
			if err := flush(); err != nil {
				return err
			}
		}
		batch = append(batch, r)
		size += n
	}
	return flush()
}

// text splits text into records that fit a frame.
func (s *session) text(t string) ([]proto.Record, error) {
	recs, err := proto.TextRecords(t)
	if err != nil {
		return nil, err
	}
	room := s.maxPayload() - 2
	var out []proto.Record
	for _, r := range recs {
		for d := r.Data; len(d) > 0; {
			n := min(len(d), room)
			out = append(out, proto.Text(string(d[:n])))
			d = d[n:]
		}
	}
	return out, nil
}

// drain waits until the dongle has handled every frame sent.
func (s *session) drain(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for s.inFlight() > 0 {
		ev, err := wait[any](s, time.Until(deadline))
		if err != nil {
			return fmt.Errorf("the dongle did not finish: %w", err)
		}
		s.handle(ev)
	}
	// Collect errors that trail the last ack.
	for {
		select {
		case ev := <-s.events:
			s.handle(ev)
		case <-time.After(100 * time.Millisecond):
			return errors.Join(s.errs...)
		}
	}
}
