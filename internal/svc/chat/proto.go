// Package chat is text chat between a viewer and the person at the host,
// during a session. docs/design/session-chat.md is the design.
//
// # Wire protocol
//
// Service "chat", in feature "chat". The viewer opens it with {"v": 1}.
// The host answers {"hello": {"max": MaxRunes}} or {"error": CODE} (and
// closes). Then, in any order, on the same stream:
//
//   - viewer to host: {"id": N, "text": "..."}; the host answers {"ack": N}
//     or {"ack": N, "error": CODE}.
//   - host to viewer: {"msg": {"text": "...", "at": UNIX_MS}}.
//   - host to viewer: {"error": "chat_off"} before the host ends the stream
//     because chat was switched off.
//
// Every message is a wire JSON message of at most MaxMessage bytes. Each end
// checks the other's text with Clean; message text is never logged or
// written to disk.
package chat

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/wire"
)

// Service is the stream service name.
const Service = "chat"

func init() { perm.Register(Service, perm.Chat) }

const (
	// MaxRunes is the most characters (code points) one message may have.
	MaxRunes = 2000
	// MaxMessage bounds one JSON message on a chat stream.
	MaxMessage = 16 << 10
)

// Codes a host answers with.
const (
	CodeEmpty      = "empty"
	CodeTooLong    = "too_long"
	CodeBadUTF8    = "bad_utf8"
	CodeTooFast    = "too_fast"
	CodeOff        = "chat_off"
	CodeBadRequest = "bad_request"
)

// Errors for the codes, and for a host without chat.
var (
	ErrEmpty       = errors.New("chat: the message is empty")
	ErrTooLong     = errors.New("chat: the message is too long")
	ErrBadUTF8     = errors.New("chat: the message is not valid UTF-8 text")
	ErrTooFast     = errors.New("chat: too many messages, wait a moment")
	ErrOff         = errors.New("chat: the host's owner switched chat off")
	ErrUnsupported = errors.New("chat: the host does not offer chat")
	ErrClosed      = errors.New("chat: the conversation has ended")
)

func codeErr(code string) error {
	switch code {
	case CodeEmpty:
		return ErrEmpty
	case CodeTooLong:
		return ErrTooLong
	case CodeBadUTF8:
		return ErrBadUTF8
	case CodeTooFast:
		return ErrTooFast
	case CodeOff:
		return ErrOff
	}
	return &RefusedError{Code: code}
}

// RefusedError is a refusal with a code this version does not know.
type RefusedError struct{ Code string }

func (e *RefusedError) Error() string { return "chat: the host refused the message (" + e.Code + ")" }

// Code returns the wire code for err ("" for errors that are not a host's
// answer).
func Code(err error) string {
	switch {
	case errors.Is(err, ErrEmpty):
		return CodeEmpty
	case errors.Is(err, ErrTooLong):
		return CodeTooLong
	case errors.Is(err, ErrBadUTF8):
		return CodeBadUTF8
	case errors.Is(err, ErrTooFast):
		return CodeTooFast
	case errors.Is(err, ErrOff):
		return CodeOff
	}
	return ""
}

type request struct {
	V int `json:"v"`
}

type hello struct {
	Max int `json:"max"`
}

type wireMsg struct {
	Text string `json:"text"`
	At   int64  `json:"at"`
}

// message is the one JSON message type on a chat stream.
type message struct {
	Hello *hello   `json:"hello,omitempty"`
	Error string   `json:"error,omitempty"`
	ID    uint64   `json:"id,omitempty"`
	Text  *string  `json:"text,omitempty"`
	Ack   uint64   `json:"ack,omitempty"`
	Msg   *wireMsg `json:"msg,omitempty"`
}

// readMessage reads one message. badUTF8 reports that the raw message was
// not valid UTF-8 (Go's JSON decoder would silently repair it); the message
// is still decoded so its id can be answered.
func readMessage(r io.Reader) (m message, badUTF8 bool, err error) {
	var raw json.RawMessage
	if err := wire.ReadJSONLimit(r, &raw, MaxMessage); err != nil {
		return message{}, false, err
	}
	badUTF8 = !utf8.Valid(raw)
	if err := json.Unmarshal(raw, &m); err != nil {
		return message{}, false, err
	}
	return m, badUTF8, nil
}

// Clean checks and tidies message text: it must be valid UTF-8 (and not
// contain U+FFFD, which a JSON decoder puts where invalid bytes were);
// line breaks become "\n"; other control characters and format characters
// (bidirectional overrides and the like, but not the zero-width joiner and
// non-joiner) are removed; white space around it is trimmed. What is left
// must not be empty or longer than MaxRunes characters.
func Clean(s string) (string, error) {
	if !utf8.ValidString(s) || strings.ContainsRune(s, utf8.RuneError) {
		return "", ErrBadUTF8
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n', r == '\t':
			return r
		case r == '\r', r == ' ', r == ' ', r == '\u0085':
			return '\n'
		case r == '‌', r == '‍':
			return r
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), unicode.Is(unicode.Co, r), unicode.Is(unicode.Cs, r):
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return "", ErrEmpty
	case utf8.RuneCountInString(s) > MaxRunes:
		return "", ErrTooLong
	}
	return s, nil
}
