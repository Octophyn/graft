// Package msgpack serves and accepts MessagePack (application/msgpack) next
// to JSON on a web.Router, chosen by the Accept and Content-Type headers:
//
//	graft.Run(web.Module(), msgpack.Module(), ...)
//
// A MessagePack body is the JSON body in another encoding: the same
// envelope, the same field names (json tags, omitempty), the same values.
// Responses are encoded to JSON as usual, generated encoders included, and
// then converted, so they can never differ from the JSON answer in shape;
// request bodies are converted to JSON and decoded by encoding/json, so
// strict mode, type errors and validation behave as for JSON. Times are
// RFC 3339 strings and []byte base64 strings, as in JSON; MessagePack
// timestamps and binary values in a request are accepted and converted to
// those forms.
//
// This is a conversion and not a separate encoder on purpose: no third-party
// library (the established Go ones are unmaintained), and one source of truth
// for the shape of every body.
package msgpack

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

// MediaType is MessagePack's registered media type; application/x-msgpack is
// accepted in requests too.
const MediaType = "application/msgpack"

// maxDepth bounds the nesting of a value, as encoding/json does (the same
// limit), so a crafted one cannot exhaust the stack and anything JSON
// accepts converts.
const maxDepth = 10000

// Format returns the MessagePack web.Format.
//
// Experimental: request decoders may change in a minor release.
func Format() web.Format { return format{} }

// Register adds MessagePack to r (both directions).
//
// Experimental: request decoders may change in a minor release.
func Register(r *web.Router) {
	r.RegisterFormat(format{})
	r.RegisterDecoder("application/x-msgpack", format{})
}

// Module registers MessagePack on the application's router.
//
// Experimental: request decoders may change in a minor release.
func Module() graft.Module {
	return graft.NewModule("web-msgpack", graft.Invoke(Register))
}

type format struct{}

func (format) MediaType() string { return MediaType }

// Encode writes v (the response envelope) as MessagePack.
func (format) Encode(w io.Writer, v any) error {
	var js bytes.Buffer
	enc := json.NewEncoder(&js)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	out, err := FromJSON(js.Bytes())
	if err != nil {
		return err
	}
	_, err = w.Write(out)
	return err
}

// Decode reads a MessagePack request body into v.
func (format) Decode(r io.Reader, v any, strict bool) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err // a *http.MaxBytesError becomes 413
	}
	if len(raw) == 0 {
		return nil // empty body: required fields are reported by validation
	}
	js, err := ToJSON(raw)
	if err != nil {
		return errs.BadRequest("INVALID_BODY", "malformed MessagePack: "+err.Error())
	}
	dec := json.NewDecoder(bytes.NewReader(js))
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(v); err != nil {
		var typ *json.UnmarshalTypeError
		if errors.As(err, &typ) {
			return errs.BadRequest("INVALID_BODY", "invalid request body").With("violations", []web.Violation{
				{Field: typ.Field, In: "body", Rule: "type", Message: "expected " + typ.Type.String() + ", got " + typ.Value}})
		}
		return errs.BadRequest("INVALID_BODY", "invalid request body: "+trimJSON(err.Error()))
	}
	return nil
}

func trimJSON(s string) string {
	if len(s) > 6 && s[:6] == "json: " {
		return s[6:]
	}
	return s
}

// ---- JSON -> MessagePack

// FromJSON converts one JSON value to MessagePack: objects to maps (keys in
// document order), integers to the smallest integer encoding, other numbers
// to float64. The value is read into a light tree first, so each byte is
// copied once however deep the value is.
//
// Experimental: request decoders may change in a minor release.
func FromJSON(js []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(js))
	dec.UseNumber()
	root, err := readJSON(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("more than one JSON value")
	}
	return root.append(make([]byte, 0, len(js)))
}

// jsonNode is one JSON value: a scalar token, or a container's children
// (keys of an object at even positions).
type jsonNode struct {
	tok      json.Token
	object   bool
	children []jsonNode
}

func readJSON(dec *json.Decoder, depth int) (jsonNode, error) {
	if depth > maxDepth {
		return jsonNode{}, errors.New("nested too deeply")
	}
	tok, err := dec.Token()
	if err != nil {
		return jsonNode{}, err
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return jsonNode{tok: tok}, nil
	}
	n := jsonNode{tok: d, object: d == '{'}
	for dec.More() {
		if n.object {
			k, err := dec.Token()
			if err != nil {
				return jsonNode{}, err
			}
			n.children = append(n.children, jsonNode{tok: k})
		}
		c, err := readJSON(dec, depth+1)
		if err != nil {
			return jsonNode{}, err
		}
		n.children = append(n.children, c)
	}
	if _, err := dec.Token(); err != nil { // the closing delimiter
		return jsonNode{}, err
	}
	return n, nil
}

func (n jsonNode) append(out []byte) ([]byte, error) {
	var err error
	switch t := n.tok.(type) {
	case json.Delim:
		if n.object {
			out = appendMapHeader(out, len(n.children)/2)
		} else {
			out = appendArrayHeader(out, len(n.children))
		}
		for _, c := range n.children {
			if out, err = c.append(out); err != nil {
				return nil, err
			}
		}
		return out, nil
	case string:
		return appendStr(out, t), nil
	case json.Number:
		return appendNumber(out, string(t))
	case bool:
		if t {
			return append(out, 0xc3), nil
		}
		return append(out, 0xc2), nil
	case nil:
		return append(out, 0xc0), nil
	}
	return nil, fmt.Errorf("unexpected JSON token %v", n.tok)
}

func appendNumber(out []byte, s string) ([]byte, error) {
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return appendInt(out, i), nil
	}
	if u, err := strconv.ParseUint(s, 10, 64); err == nil {
		return binary.BigEndian.AppendUint64(append(out, 0xcf), u), nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil, err
	}
	return binary.BigEndian.AppendUint64(append(out, 0xcb), math.Float64bits(f)), nil
}

func appendInt(out []byte, i int64) []byte {
	switch {
	case i >= 0 && i < 128:
		return append(out, byte(i))
	case i >= -32 && i < 0:
		return append(out, byte(0xe0|(i+32)))
	case i >= 0 && i <= math.MaxUint8:
		return append(out, 0xcc, byte(i))
	case i >= 0 && i <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(out, 0xcd), uint16(i))
	case i >= 0 && i <= math.MaxUint32:
		return binary.BigEndian.AppendUint32(append(out, 0xce), uint32(i))
	case i >= 0:
		return binary.BigEndian.AppendUint64(append(out, 0xcf), uint64(i))
	case i >= math.MinInt8:
		return append(out, 0xd0, byte(int8(i)))
	case i >= math.MinInt16:
		return binary.BigEndian.AppendUint16(append(out, 0xd1), uint16(int16(i)))
	case i >= math.MinInt32:
		return binary.BigEndian.AppendUint32(append(out, 0xd2), uint32(int32(i)))
	}
	return binary.BigEndian.AppendUint64(append(out, 0xd3), uint64(i))
}

func appendStr(out []byte, s string) []byte {
	n := len(s)
	switch {
	case n < 32:
		out = append(out, byte(0xa0|n))
	case n <= math.MaxUint8:
		out = append(out, 0xd9, byte(n))
	case n <= math.MaxUint16:
		out = binary.BigEndian.AppendUint16(append(out, 0xda), uint16(n))
	default:
		out = binary.BigEndian.AppendUint32(append(out, 0xdb), uint32(n))
	}
	return append(out, s...)
}

func appendMapHeader(out []byte, n int) []byte {
	switch {
	case n < 16:
		return append(out, byte(0x80|n))
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(out, 0xde), uint16(n))
	}
	return binary.BigEndian.AppendUint32(append(out, 0xdf), uint32(n))
}

func appendArrayHeader(out []byte, n int) []byte {
	switch {
	case n < 16:
		return append(out, byte(0x90|n))
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(out, 0xdc), uint16(n))
	}
	return binary.BigEndian.AppendUint32(append(out, 0xdd), uint32(n))
}

// ---- MessagePack -> JSON

// ToJSON converts one MessagePack value to JSON. Map keys must be strings;
// binary values become base64 strings and timestamps RFC 3339 strings (their
// JSON forms in Go); NaN, infinities and extension types other than the
// timestamp are refused. Every declared length is checked against the bytes
// that remain, so a crafted value cannot make it allocate out of proportion.
//
// Experimental: request decoders may change in a minor release.
func ToJSON(mp []byte) ([]byte, error) {
	d := &reader{b: mp}
	var out bytes.Buffer
	if err := d.value(&out, 0); err != nil {
		return nil, err
	}
	if d.i != len(d.b) {
		return nil, fmt.Errorf("%d bytes after the value", len(d.b)-d.i)
	}
	return out.Bytes(), nil
}

type reader struct {
	b []byte
	i int
}

var errShort = errors.New("truncated")

func (d *reader) take(n int) ([]byte, error) {
	if n < 0 || n > len(d.b)-d.i {
		return nil, errShort
	}
	s := d.b[d.i : d.i+n]
	d.i += n
	return s, nil
}

func (d *reader) uint(n int) (uint64, error) {
	s, err := d.take(n)
	if err != nil {
		return 0, err
	}
	var v uint64
	for _, c := range s {
		v = v<<8 | uint64(c)
	}
	return v, nil
}

// count reads a length of n bytes and checks that at least min*length bytes
// remain for what it announces.
func (d *reader) count(n, min int) (int, error) {
	v, err := d.uint(n)
	if err != nil {
		return 0, err
	}
	if v > uint64(len(d.b)-d.i)/uint64(max(min, 1)) {
		return 0, errShort
	}
	return int(v), nil
}

func (d *reader) value(out *bytes.Buffer, depth int) error {
	if depth > maxDepth {
		return errors.New("nested too deeply")
	}
	tb, err := d.take(1)
	if err != nil {
		return err
	}
	c := tb[0]
	switch {
	case c <= 0x7f:
		out.WriteString(strconv.Itoa(int(c)))
		return nil
	case c >= 0xe0:
		out.WriteString(strconv.Itoa(int(int8(c))))
		return nil
	case c&0xf0 == 0x80:
		return d.mapBody(out, int(c&0x0f), depth)
	case c&0xf0 == 0x90:
		return d.arrayBody(out, int(c&0x0f), depth)
	case c&0xe0 == 0xa0:
		return d.str(out, int(c&0x1f))
	}
	switch c {
	case 0xc0:
		out.WriteString("null")
	case 0xc2:
		out.WriteString("false")
	case 0xc3:
		out.WriteString("true")
	case 0xcc, 0xcd, 0xce, 0xcf:
		v, err := d.uint(1 << (c - 0xcc))
		if err != nil {
			return err
		}
		out.WriteString(strconv.FormatUint(v, 10))
	case 0xd0, 0xd1, 0xd2, 0xd3:
		n := 1 << (c - 0xd0)
		v, err := d.uint(n)
		if err != nil {
			return err
		}
		shift := 64 - 8*n
		out.WriteString(strconv.FormatInt(int64(v<<shift)>>shift, 10))
	case 0xca, 0xcb:
		var f float64
		if c == 0xca {
			v, err := d.uint(4)
			if err != nil {
				return err
			}
			f = float64(math.Float32frombits(uint32(v)))
		} else {
			v, err := d.uint(8)
			if err != nil {
				return err
			}
			f = math.Float64frombits(v)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return errors.New("NaN and infinities have no JSON form")
		}
		b, _ := json.Marshal(f)
		out.Write(b)
	case 0xd9, 0xda, 0xdb:
		n, err := d.count(1<<(c-0xd9), 1)
		if err != nil {
			return err
		}
		return d.str(out, n)
	case 0xc4, 0xc5, 0xc6:
		n, err := d.count(1<<(c-0xc4), 1)
		if err != nil {
			return err
		}
		s, err := d.take(n)
		if err != nil {
			return err
		}
		out.WriteByte('"')
		out.WriteString(base64.StdEncoding.EncodeToString(s))
		out.WriteByte('"')
	case 0xdc, 0xdd:
		n, err := d.count(2<<(c-0xdc), 1)
		if err != nil {
			return err
		}
		return d.arrayBody(out, n, depth)
	case 0xde, 0xdf:
		n, err := d.count(2<<(c-0xde), 2)
		if err != nil {
			return err
		}
		return d.mapBody(out, n, depth)
	case 0xd6, 0xd7, 0xc7:
		return d.timestamp(out, c)
	default:
		return fmt.Errorf("unsupported MessagePack type 0x%02x", c)
	}
	return nil
}

func (d *reader) str(out *bytes.Buffer, n int) error {
	s, err := d.take(n)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(string(s)) // escapes; invalid UTF-8 becomes U+FFFD
	out.Write(b)
	return nil
}

func (d *reader) arrayBody(out *bytes.Buffer, n, depth int) error {
	out.WriteByte('[')
	for k := range n {
		if k > 0 {
			out.WriteByte(',')
		}
		if err := d.value(out, depth+1); err != nil {
			return err
		}
	}
	out.WriteByte(']')
	return nil
}

func (d *reader) mapBody(out *bytes.Buffer, n, depth int) error {
	out.WriteByte('{')
	for k := range n {
		if k > 0 {
			out.WriteByte(',')
		}
		tb, err := d.take(1)
		if err != nil {
			return err
		}
		c := tb[0]
		var kn int
		switch {
		case c&0xe0 == 0xa0:
			kn = int(c & 0x1f)
		case c == 0xd9 || c == 0xda || c == 0xdb:
			if kn, err = d.count(1<<(c-0xd9), 1); err != nil {
				return err
			}
		default:
			return errors.New("map keys must be strings")
		}
		if err := d.str(out, kn); err != nil {
			return err
		}
		out.WriteByte(':')
		if err := d.value(out, depth+1); err != nil {
			return err
		}
	}
	out.WriteByte('}')
	return nil
}

// timestamp reads the timestamp extension (type -1) as an RFC 3339 string.
func (d *reader) timestamp(out *bytes.Buffer, c byte) error {
	size := map[byte]int{0xd6: 4, 0xd7: 8}[c]
	if c == 0xc7 {
		n, err := d.uint(1)
		if err != nil {
			return err
		}
		size = int(n)
	}
	tb, err := d.take(1)
	if err != nil {
		return err
	}
	if int8(tb[0]) != -1 {
		return fmt.Errorf("unsupported MessagePack extension type %d", int8(tb[0]))
	}
	var t time.Time
	switch size {
	case 4:
		s, err := d.uint(4)
		if err != nil {
			return err
		}
		t = time.Unix(int64(s), 0)
	case 8:
		v, err := d.uint(8)
		if err != nil {
			return err
		}
		if v>>34 >= 1e9 {
			return errors.New("malformed timestamp: nanoseconds out of range")
		}
		t = time.Unix(int64(v&0x3ffffffff), int64(v>>34))
	case 12:
		ns, err := d.uint(4)
		if err != nil {
			return err
		}
		s, err := d.uint(8)
		if err != nil {
			return err
		}
		if ns >= 1e9 {
			return errors.New("malformed timestamp: nanoseconds out of range")
		}
		t = time.Unix(int64(s), int64(ns))
	default:
		return errors.New("malformed timestamp")
	}
	b, err := json.Marshal(t.UTC())
	if err != nil { // a year outside 0-9999 has no RFC 3339 form
		return errors.New("timestamp out of range")
	}
	out.Write(b)
	return nil
}
