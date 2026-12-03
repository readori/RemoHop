package chat

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/wire"
)

// Incoming is a message from the person at the host.
type Incoming struct {
	Text string
	At   time.Time
}

// Client is the viewer's end of a chat stream.
type Client struct {
	s   peer.Stream
	max int

	wmu    sync.Mutex
	mu     sync.Mutex
	nextID uint64
	wait   map[uint64]chan error
	err    error

	in   chan Incoming
	done chan struct{}
}

// Open starts chat with the host on c. It fails with ErrOff when the
// host's owner switched chat off (or did not allow it for this session),
// and ErrUnsupported when the host has no chat.
func Open(ctx context.Context, c *peer.Conn) (*Client, error) {
	s, err := c.Open(ctx, Service, request{V: 1})
	if err != nil {
		return nil, openErr(err)
	}
	stop := context.AfterFunc(ctx, s.Reset)
	m, _, err := readMessage(s)
	stop()
	if err != nil {
		s.Reset()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if m.Error != "" || m.Hello == nil {
		s.Close()
		if m.Error == "" {
			return nil, errors.New("chat: the host did not say hello")
		}
		return nil, codeErr(m.Error)
	}
	cl := &Client{s: s, max: m.Hello.Max, wait: map[uint64]chan error{}, in: make(chan Incoming, outQueue), done: make(chan struct{})}
	go cl.read()
	return cl, nil
}

// openErr turns the host's refusal of the stream into ErrOff or
// ErrUnsupported where it is one.
func openErr(err error) error {
	re, ok := errors.AsType[*peer.RemoteError](err)
	if !ok {
		return err
	}
	switch {
	case re.Message == peer.ErrUnknownService:
		return ErrUnsupported
	case strings.Contains(re.Message, `"chat"`):
		// The host's refusal for a feature that is switched off or not
		// allowed for this session names the feature.
		return ErrOff
	}
	return err
}

// Max is the host's length cap, in characters.
func (c *Client) Max() int { return c.max }

// Messages delivers the host's messages; it is closed when the stream ends.
func (c *Client) Messages() <-chan Incoming { return c.in }

// Done is closed when the stream has ended; Err then says why.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err is why the stream ended: ErrOff, ErrClosed, or a transport error.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close ends the stream.
func (c *Client) Close() error {
	c.s.Close()
	return nil
}

// Send sends text and waits for the host to take it. The text is checked
// here first, as the host will (Clean).
func (c *Client) Send(ctx context.Context, text string) error {
	text, err := Clean(text)
	if err != nil {
		return err
	}
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return err
	}
	c.nextID++
	id := c.nextID
	ch := make(chan error, 1)
	c.wait[id] = ch
	c.mu.Unlock()
	if err := c.write(message{ID: id, Text: &text}); err != nil {
		c.mu.Lock()
		delete(c.wait, id)
		c.mu.Unlock()
		return err
	}
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.wait, id)
		c.mu.Unlock()
		return ctx.Err()
	}
}

// write sends one message on the stream.
func (c *Client) write(m message) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return wire.WriteJSON(c.s, m)
}

func (c *Client) read() {
	err := ErrClosed
	defer func() {
		c.mu.Lock()
		c.err = err
		for id, ch := range c.wait {
			ch <- err
			delete(c.wait, id)
		}
		c.mu.Unlock()
		close(c.in)
		close(c.done)
	}()
	for {
		m, bad, rerr := readMessage(c.s)
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				err = rerr
			}
			return
		}
		switch {
		case m.Ack != 0:
			c.mu.Lock()
			ch := c.wait[m.Ack]
			delete(c.wait, m.Ack)
			c.mu.Unlock()
			if ch != nil {
				var e error
				if m.Error != "" {
					e = codeErr(m.Error)
				}
				ch <- e
			}
		case m.Error != "":
			err = codeErr(m.Error)
			if err != ErrOff {
				err = ErrClosed
			}
			c.s.Close()
			return
		case m.Msg != nil:
			if bad {
				continue
			}
			text, cerr := Clean(m.Msg.Text)
			if cerr != nil {
				continue // the host's text is checked like the viewer's
			}
			select {
			case c.in <- Incoming{Text: text, At: time.UnixMilli(m.Msg.At)}:
			default:
				// Nobody reads: drop rather than stall the acks.
			}
		}
	}
}

func ignoreEOF(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil
	}
	return err
}
