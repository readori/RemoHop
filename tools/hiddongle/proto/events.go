package proto

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
)

// Challenge is the dongle's answer to hello.
type Challenge struct {
	Nonce        [NonceLen]byte
	Major, Minor byte
	Features     uint16
	State        byte
}

// Ack reports the last completed frame and the free queue slots.
type Ack struct {
	Seq     uint16
	Credits byte
}

// Error reports a refused frame or record.
type Error struct {
	Seq   uint16
	Index byte
	Code  byte
}

func (e Error) Error() string {
	return fmt.Sprintf("dongle refused frame %d record %d: %s", e.Seq, e.Index, ErrorName(e.Code))
}

// ErrorName names an error code.
func ErrorName(code byte) string {
	switch code {
	case ErrCodeFrame:
		return "bad frame"
	case ErrCodeVersion:
		return "bad version"
	case ErrCodeRecord:
		return "bad record"
	case ErrCodeUnsupported:
		return "unsupported record"
	case ErrCodeNotAuthorised:
		return "not authorised"
	case ErrCodeBusy:
		return "busy (no credit)"
	case ErrCodeNotPairing:
		return "not in pairing mode"
	}
	return fmt.Sprintf("code %d", code)
}

// AuthResult is the dongle's answer to auth.
type AuthResult struct {
	OK    bool
	Proof [ProofLen]byte
}

// ParseEvent turns a valid event record into *Challenge, *AuthResult,
// *Ack, *Error, Pong ([]byte) or ClaimResult (bool).
func ParseEvent(r Record) (any, error) {
	if !eventOK(r) {
		return nil, fmt.Errorf("proto: bad event %s", DescribeRecord(r))
	}
	d := r.Data
	switch r.Type {
	case TypeChallenge:
		c := &Challenge{Major: d[16], Minor: d[17], Features: binary.LittleEndian.Uint16(d[18:]), State: d[20]}
		copy(c.Nonce[:], d)
		return c, nil
	case TypeAuthResult:
		a := &AuthResult{OK: d[0] == 1}
		if a.OK {
			copy(a.Proof[:], d[1:])
		}
		return a, nil
	case TypeAck:
		return &Ack{Seq: binary.LittleEndian.Uint16(d), Credits: d[2]}, nil
	case TypeError:
		return &Error{Seq: binary.LittleEndian.Uint16(d), Index: d[2], Code: d[3]}, nil
	case TypePong:
		return Pong(append([]byte(nil), d...)), nil
	case TypeClaimResult:
		return ClaimResult(d[0] == 1), nil
	}
	return nil, fmt.Errorf("proto: unknown event 0x%02x", r.Type)
}

// Pong is the echo of a ping.
type Pong []byte

// ClaimResult says whether the dongle stored the claimed key.
type ClaimResult bool

// AppProof is the app's proof for auth:
// HMAC-SHA256(key, "RHD1 app" | dongle nonce | app nonce), first 16 bytes.
func AppProof(key [KeyLen]byte, dongleNonce, appNonce [NonceLen]byte) [ProofLen]byte {
	return proof(key, "RHD1 app", dongleNonce[:], appNonce[:])
}

// DongleProof is the dongle's proof in auth result:
// HMAC-SHA256(key, "RHD1 dongle" | app nonce | dongle nonce), first 16 bytes.
func DongleProof(key [KeyLen]byte, dongleNonce, appNonce [NonceLen]byte) [ProofLen]byte {
	return proof(key, "RHD1 dongle", appNonce[:], dongleNonce[:])
}

func proof(key [KeyLen]byte, label string, a, b []byte) [ProofLen]byte {
	m := hmac.New(sha256.New, key[:])
	m.Write([]byte(label))
	m.Write(a)
	m.Write(b)
	var out [ProofLen]byte
	copy(out[:], m.Sum(nil))
	return out
}
