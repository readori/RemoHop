package main

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// Entitlements: the release's apps carry exactly the ones in
// packaging/quick/RemoHop.entitlements (the microphone, for Talk), the
// command-line binary none. Only boolean entitlements that are true are
// supported; anything else in the signature is refused.

const (
	csMagicEntitlements    = 0xfade7171
	csMagicDEREntitlements = 0xfade7172
)

// readEntitlements reads an entitlements property list file.
func readEntitlements(path string) (map[string]bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	m, err := parsePlistEntitlements(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(m) == 0 {
		return nil, fmt.Errorf("%s: no entitlements", path)
	}
	return m, nil
}

// parsePlistEntitlements reads <plist><dict> of <key>…</key><true/> pairs.
func parsePlistEntitlements(b []byte) (map[string]bool, error) {
	d := xml.NewDecoder(bytes.NewReader(b))
	d.Strict = true
	var path []string
	m := map[string]bool{}
	key, haveKey := "", false
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("entitlements: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			path = append(path, t.Name.Local)
			switch strings.Join(path, "/") {
			case "plist", "plist/dict":
			case "plist/dict/key":
				if haveKey {
					return nil, errors.New("entitlements: a key without a value")
				}
				var s string
				if err := d.DecodeElement(&s, &t); err != nil {
					return nil, fmt.Errorf("entitlements: %w", err)
				}
				path = path[:len(path)-1]
				if s == "" || m[s] {
					return nil, fmt.Errorf("entitlements: empty or repeated key %q", s)
				}
				key, haveKey = s, true
			case "plist/dict/true":
				if !haveKey {
					return nil, errors.New("entitlements: a value without a key")
				}
				m[key], haveKey = true, false
			default:
				return nil, fmt.Errorf("entitlements: unexpected <%s> (only keys that are true are allowed)", t.Name.Local)
			}
		case xml.EndElement:
			path = path[:len(path)-1]
		case xml.CharData:
			if len(bytes.TrimSpace(t)) != 0 {
				return nil, errors.New("entitlements: unexpected text")
			}
		}
	}
	if haveKey {
		return nil, errors.New("entitlements: a key without a value")
	}
	return m, nil
}

// parseDEREntitlements reads the DER form codesign also embeds:
// [APPLICATION 16] { INTEGER 1, [CONTEXT 16] { SEQUENCE { UTF8String key,
// BOOLEAN true } ... } }.
func parseDEREntitlements(b []byte) (map[string]bool, error) {
	bad := errors.New("entitlements (DER): unexpected encoding")
	top, rest, err := derTLV(b, 0x70)
	if err != nil || len(rest) != 0 {
		return nil, bad
	}
	ver, rest, err := derTLV(top, 0x02)
	if err != nil || !bytes.Equal(ver, []byte{1}) {
		return nil, bad
	}
	dict, rest, err := derTLV(rest, 0xb0)
	if err != nil || len(rest) != 0 {
		return nil, bad
	}
	m := map[string]bool{}
	for len(dict) > 0 {
		var pair []byte
		if pair, dict, err = derTLV(dict, 0x30); err != nil {
			return nil, bad
		}
		k, r, err := derTLV(pair, 0x0c)
		if err != nil {
			return nil, bad
		}
		v, r, err := derTLV(r, 0x01)
		if err != nil || len(r) != 0 || !bytes.Equal(v, []byte{0xff}) {
			return nil, errors.New("entitlements (DER): only keys that are true are allowed")
		}
		if len(k) == 0 || m[string(k)] {
			return nil, bad
		}
		m[string(k)] = true
	}
	return m, nil
}

// derTLV reads one element with the given tag (definite lengths only).
func derTLV(b []byte, tag byte) (val, rest []byte, err error) {
	if len(b) < 2 || b[0] != tag {
		return nil, nil, errors.New("tag")
	}
	n, hdr := int(b[1]), 2
	if n&0x80 != 0 {
		k := n & 0x7f
		if k == 0 || k > 3 || len(b) < 2+k {
			return nil, nil, errors.New("length")
		}
		n = 0
		for _, c := range b[2 : 2+k] {
			n = n<<8 | int(c)
		}
		hdr += k
	}
	if len(b)-hdr < n {
		return nil, nil, errors.New("length")
	}
	return b[hdr : hdr+n], b[hdr+n:], nil
}

// checkEntitlementBlob checks an entitlements blob of the signature
// against what is wanted.
func checkEntitlementBlob(blob []byte, der bool, wanted map[string]bool) error {
	if wanted == nil {
		return errors.New("the signature carries entitlements; this file is signed without any")
	}
	magic := uint32(csMagicEntitlements)
	if der {
		magic = csMagicDEREntitlements
	}
	if binary.BigEndian.Uint32(blob) != magic {
		return errors.New("bad entitlements blob")
	}
	var got map[string]bool
	var err error
	if der {
		got, err = parseDEREntitlements(blob[8:])
	} else {
		got, err = parsePlistEntitlements(blob[8:])
	}
	if err != nil {
		return err
	}
	if g, w := entList(got), entList(wanted); g != w {
		return fmt.Errorf("the signature's entitlements are %s, want %s", g, w)
	}
	return nil
}

func entList(m map[string]bool) string {
	var k []string
	for s := range m {
		k = append(k, s)
	}
	sort.Strings(k)
	return "[" + strings.Join(k, " ") + "]"
}
