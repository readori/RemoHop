package printq

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// The little of IPP (RFC 8010, 8011) the host's printer speaks: enough for
// the CUPS "ipp" backend, the IPP class driver of Windows and any other IPP
// client to send it a document.

// Operations.
const (
	opPrintJob            = 0x0002
	opValidateJob         = 0x0004
	opCancelJob           = 0x0008
	opGetJobAttributes    = 0x0009
	opGetJobs             = 0x000A
	opGetPrinterAttribute = 0x000B
)

// Status codes.
const (
	statusOK                   = 0x0000
	statusBadRequest           = 0x0400
	statusNotFound             = 0x0406
	statusDocumentFormat       = 0x040A
	statusRequestTooLarge      = 0x0409
	statusInternalError        = 0x0500
	statusOperationUnsupported = 0x0501
	statusVersionUnsupported   = 0x0503
	statusBusy                 = 0x0507
)

// Delimiter tags.
const (
	tagOperation = 0x01
	tagJob       = 0x02
	tagEnd       = 0x03
	tagPrinter   = 0x04
)

// Value tags.
const (
	tagInteger    = 0x21
	tagBoolean    = 0x22
	tagEnum       = 0x23
	tagResolution = 0x32
	tagRange      = 0x33
	tagBeginCol   = 0x34
	tagEndCol     = 0x37
	tagMemberName = 0x4A
	tagText       = 0x41
	tagName       = 0x42
	tagKeyword    = 0x44
	tagURI        = 0x45
	tagCharset    = 0x47
	tagLanguage   = 0x48
	tagMIME       = 0x49
)

// maxAttrBytes bounds the attributes of a request, before the document.
const maxAttrBytes = 64 << 10

type attr struct {
	group byte
	tag   byte
	name  string
	vals  [][]byte
}

type ippMessage struct {
	major, minor byte
	code         uint16 // operation or status
	requestID    uint32
	attrs        []attr
}

// readMessage reads an IPP message's header and attributes from r, which
// is left at the start of the document data.
func readMessage(r *bufio.Reader) (*ippMessage, error) {
	lr := &io.LimitedReader{R: r, N: maxAttrBytes}
	var h [8]byte
	if _, err := io.ReadFull(lr, h[:]); err != nil {
		return nil, errors.New("short IPP header")
	}
	m := &ippMessage{major: h[0], minor: h[1], code: binary.BigEndian.Uint16(h[2:]), requestID: binary.BigEndian.Uint32(h[4:])}
	var group byte
	for {
		var t [1]byte
		if _, err := io.ReadFull(lr, t[:]); err != nil {
			return nil, errors.New("IPP attributes are not ended")
		}
		tag := t[0]
		if tag == tagEnd {
			return m, nil
		}
		if tag < 0x10 { // the start of a group
			group = tag
			continue
		}
		name, err := readField(lr)
		if err != nil {
			return nil, err
		}
		val, err := readField(lr)
		if err != nil {
			return nil, err
		}
		// An attribute with no name is another value of the one before.
		if len(name) == 0 && len(m.attrs) > 0 {
			last := &m.attrs[len(m.attrs)-1]
			last.vals = append(last.vals, val)
			continue
		}
		m.attrs = append(m.attrs, attr{group: group, tag: tag, name: string(name), vals: [][]byte{val}})
	}
}

func readField(r io.Reader) ([]byte, error) {
	var n [2]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return nil, errors.New("truncated IPP attribute")
	}
	b := make([]byte, binary.BigEndian.Uint16(n[:]))
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, errors.New("truncated IPP attribute")
	}
	return b, nil
}

// get returns the first value of the operation attribute name, as text.
func (m *ippMessage) get(name string) (string, bool) {
	for _, a := range m.attrs {
		if a.group == tagOperation && a.name == name && len(a.vals) > 0 {
			return string(a.vals[0]), true
		}
	}
	return "", false
}

// getInt returns the integer operation attribute name.
func (m *ippMessage) getInt(name string) (int32, bool) {
	for _, a := range m.attrs {
		if a.group == tagOperation && a.name == name && len(a.vals) > 0 && len(a.vals[0]) == 4 {
			return int32(binary.BigEndian.Uint32(a.vals[0])), true
		}
	}
	return 0, false
}

// response builds an IPP response.
type response struct {
	buf   []byte
	group byte
}

func newResponse(req *ippMessage, status uint16) *response {
	major, minor := req.major, req.minor
	if major != 1 && major != 2 {
		major, minor = 1, 1
	}
	r := &response{}
	r.buf = append(r.buf, major, minor)
	r.buf = binary.BigEndian.AppendUint16(r.buf, status)
	r.buf = binary.BigEndian.AppendUint32(r.buf, req.requestID)
	r.begin(tagOperation)
	r.str(tagCharset, "attributes-charset", "utf-8")
	r.str(tagLanguage, "attributes-natural-language", "en")
	return r
}

func (r *response) begin(group byte) {
	r.buf = append(r.buf, group)
	r.group = group
}

func (r *response) raw(tag byte, name string, vals ...[]byte) {
	for i, v := range vals {
		n := name
		if i > 0 {
			n = ""
		}
		r.field(tag, n, v)
	}
}

// appendAttr appends an attribute with one value to an IPP message.
func appendAttr(b []byte, tag byte, name, val string) []byte {
	b = append(b, tag)
	b = binary.BigEndian.AppendUint16(b, uint16(len(name)))
	b = append(b, name...)
	b = binary.BigEndian.AppendUint16(b, uint16(len(val)))
	return append(b, val...)
}

// member is a member of a collection: a value, or (sub) a collection.
type member struct {
	name string
	tag  byte
	val  []byte
	sub  []member
}

func intMember(name string, v int32) member {
	return member{name: name, tag: tagInteger, val: binary.BigEndian.AppendUint32(nil, uint32(v))}
}

// field appends one attribute or value.
func (r *response) field(tag byte, name string, val []byte) {
	r.buf = append(r.buf, tag)
	r.buf = binary.BigEndian.AppendUint16(r.buf, uint16(len(name)))
	r.buf = append(r.buf, name...)
	r.buf = binary.BigEndian.AppendUint16(r.buf, uint16(len(val)))
	r.buf = append(r.buf, val...)
}

// collection appends an attribute whose values are collections (RFC 8010
// section 3.1.6).
func (r *response) collection(name string, vals ...[]member) {
	for i, ms := range vals {
		n := name
		if i > 0 {
			n = ""
		}
		r.field(tagBeginCol, n, nil)
		r.members(ms)
		r.field(tagEndCol, "", nil)
	}
}

func (r *response) members(ms []member) {
	for _, m := range ms {
		r.field(tagMemberName, "", []byte(m.name))
		if m.sub != nil {
			r.field(tagBeginCol, "", nil)
			r.members(m.sub)
			r.field(tagEndCol, "", nil)
			continue
		}
		r.field(m.tag, "", m.val)
	}
}

// rangeInt appends a rangeOfInteger attribute.
func (r *response) rangeInt(name string, lo, hi int32) {
	v := binary.BigEndian.AppendUint32(nil, uint32(lo))
	r.field(tagRange, name, binary.BigEndian.AppendUint32(v, uint32(hi)))
}

// resolution appends a resolution attribute, in dots per inch.
func (r *response) resolution(name string, dpi ...int32) {
	for i, d := range dpi {
		n := name
		if i > 0 {
			n = ""
		}
		v := binary.BigEndian.AppendUint32(nil, uint32(d))
		v = binary.BigEndian.AppendUint32(v, uint32(d))
		r.field(tagResolution, n, append(v, 3))
	}
}

func (r *response) str(tag byte, name string, vals ...string) {
	b := make([][]byte, len(vals))
	for i, v := range vals {
		if len(v) > 1023 {
			v = v[:1023]
		}
		b[i] = []byte(v)
	}
	r.raw(tag, name, b...)
}

func (r *response) ints(tag byte, name string, vals ...int32) {
	b := make([][]byte, len(vals))
	for i, v := range vals {
		b[i] = binary.BigEndian.AppendUint32(nil, uint32(v))
	}
	r.raw(tag, name, b...)
}

func (r *response) boolean(name string, v bool) {
	b := byte(0)
	if v {
		b = 1
	}
	r.raw(tagBoolean, name, []byte{b})
}

func (r *response) message(text string) {
	if r.group == tagOperation {
		r.str(tagText, "status-message", text)
	}
}

func (r *response) bytes() []byte { return append(r.buf, tagEnd) }

func (m *ippMessage) String() string {
	return fmt.Sprintf("IPP %d.%d op 0x%04x id %d", m.major, m.minor, m.code, m.requestID)
}
