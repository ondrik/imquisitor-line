package suggestdump

// A small Thrift Compact Protocol codec, enough to send one call to LINE's
// main servers and decode whatever comes back without knowing its schema.

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"
)

// Compact protocol type ids.
const (
	ctStop      = 0
	ctBoolTrue  = 1
	ctBoolFalse = 2
	ctByte      = 3
	ctI16       = 4
	ctI32       = 5
	ctI64       = 6
	ctDouble    = 7
	ctBinary    = 8
	ctList      = 9
	ctSet       = 10
	ctMap       = 11
	ctStruct    = 12
)

// Message types.
const (
	msgCall      = 1
	msgReply     = 2
	msgException = 3
)

// Value is a Thrift value to encode: I32, I64, Str, Struct or StrList.
type Value interface{ ctype() byte }

type (
	I32     int32
	I64     int64
	Str     string
	StrList []string
	Struct  []Field
)

// Field is one numbered field of a Struct.
type Field struct {
	ID int16
	V  Value
}

func (I32) ctype() byte     { return ctI32 }
func (I64) ctype() byte     { return ctI64 }
func (Str) ctype() byte     { return ctBinary }
func (StrList) ctype() byte { return ctList }
func (Struct) ctype() byte  { return ctStruct }

func putUvarint(b []byte, v uint64) []byte { return binary.AppendUvarint(b, v) }
func zigzag32(v int32) uint64              { return uint64(uint32((v << 1) ^ (v >> 31))) }
func zigzag64(v int64) uint64              { return uint64((v << 1) ^ (v >> 63)) }

func appendValue(b []byte, v Value) []byte {
	switch v := v.(type) {
	case I32:
		return putUvarint(b, zigzag32(int32(v)))
	case I64:
		return putUvarint(b, zigzag64(int64(v)))
	case Str:
		b = putUvarint(b, uint64(len(v)))
		return append(b, v...)
	case StrList:
		if len(v) < 15 {
			b = append(b, byte(len(v))<<4|ctBinary)
		} else {
			b = append(b, 0xf0|ctBinary)
			b = putUvarint(b, uint64(len(v)))
		}
		for _, s := range v {
			b = appendValue(b, Str(s))
		}
		return b
	case Struct:
		return appendStruct(b, v)
	}
	panic(fmt.Sprintf("suggestdump: cannot encode %T", v))
}

func appendStruct(b []byte, fields Struct) []byte {
	last := int16(0)
	for _, f := range fields {
		t := f.V.ctype()
		if d := f.ID - last; d > 0 && d <= 15 {
			b = append(b, byte(d)<<4|t)
		} else {
			b = append(b, t)
			b = putUvarint(b, zigzag32(int32(f.ID)))
		}
		last = f.ID
		b = appendValue(b, f.V)
	}
	return append(b, ctStop)
}

// EncodeCall encodes a Thrift call message with the given arguments struct.
func EncodeCall(method string, seq int32, args Struct) []byte {
	return encodeMessage(msgCall, method, seq, args)
}

func encodeMessage(typ byte, method string, seq int32, args Struct) []byte {
	b := []byte{0x82, typ<<5 | 1}
	b = putUvarint(b, uint64(uint32(seq)))
	b = appendValue(b, Str(method))
	return appendStruct(b, args)
}

// Reply is a decoded Thrift message.
type Reply struct {
	Method string `json:"method"`
	Type   string `json:"type"`
	Seq    int32  `json:"seq"`
	// Body is the result struct: field "0" is the return value, other
	// fields are declared exceptions. Structs are maps keyed by field id.
	Body any `json:"body"`
}

type decoder struct {
	b     []byte
	depth int
}

var errShort = errors.New("truncated data")

func (d *decoder) byte() (byte, error) {
	if len(d.b) == 0 {
		return 0, errShort
	}
	c := d.b[0]
	d.b = d.b[1:]
	return c, nil
}

func (d *decoder) uvarint() (uint64, error) {
	v, n := binary.Uvarint(d.b)
	if n <= 0 {
		return 0, errShort
	}
	d.b = d.b[n:]
	return v, nil
}

func (d *decoder) zz() (int64, error) {
	u, err := d.uvarint()
	return int64(u>>1) ^ -int64(u&1), err
}

func (d *decoder) bytes() ([]byte, error) {
	n, err := d.uvarint()
	if err != nil {
		return nil, err
	}
	if n > uint64(len(d.b)) {
		return nil, errShort
	}
	v := d.b[:n]
	d.b = d.b[n:]
	return v, nil
}

func binaryValue(v []byte) any {
	if utf8.Valid(v) {
		return string(v)
	}
	return "base64:" + base64.StdEncoding.EncodeToString(v)
}

func (d *decoder) value(t byte) (any, error) {
	switch t {
	case ctBoolTrue:
		return true, nil
	case ctBoolFalse:
		return false, nil
	case ctByte:
		c, err := d.byte()
		return int8(c), err
	case ctI16, ctI32, ctI64:
		return d.zz()
	case ctDouble:
		if len(d.b) < 8 {
			return nil, errShort
		}
		v := math.Float64frombits(binary.LittleEndian.Uint64(d.b))
		d.b = d.b[8:]
		return v, nil
	case ctBinary:
		v, err := d.bytes()
		if err != nil {
			return nil, err
		}
		return binaryValue(v), nil
	case ctList, ctSet:
		h, err := d.byte()
		if err != nil {
			return nil, err
		}
		n, et := uint64(h>>4), h&0x0f
		if n == 15 {
			if n, err = d.uvarint(); err != nil {
				return nil, err
			}
		}
		if n > uint64(len(d.b)) {
			return nil, errShort
		}
		out := make([]any, 0, n)
		for range n {
			var v any
			if et == ctBoolTrue || et == ctBoolFalse {
				c, err := d.byte()
				if err != nil {
					return nil, err
				}
				v = c == ctBoolTrue
			} else if v, err = d.nested(et); err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case ctMap:
		n, err := d.uvarint()
		if err != nil || n == 0 {
			return map[string]any{}, err
		}
		h, err := d.byte()
		if err != nil {
			return nil, err
		}
		if n > uint64(len(d.b)) {
			return nil, errShort
		}
		kt, vt := h>>4, h&0x0f
		out := make(map[string]any, n)
		for range n {
			k, err := d.nested(kt)
			if err != nil {
				return nil, err
			}
			v, err := d.nested(vt)
			if err != nil {
				return nil, err
			}
			out[fmt.Sprint(k)] = v
		}
		return out, nil
	case ctStruct:
		return d.structure()
	}
	return nil, fmt.Errorf("unknown compact type %d", t)
}

func (d *decoder) nested(t byte) (any, error) {
	if d.depth++; d.depth > 64 {
		return nil, errors.New("nesting too deep")
	}
	defer func() { d.depth-- }()
	return d.value(t)
}

func (d *decoder) structure() (map[string]any, error) {
	out := map[string]any{}
	id := int64(0)
	for {
		h, err := d.byte()
		if err != nil {
			return nil, err
		}
		t := h & 0x0f
		if t == ctStop {
			return out, nil
		}
		if delta := int64(h >> 4); delta != 0 {
			id += delta
		} else if id, err = d.zz(); err != nil {
			return nil, err
		}
		v, err := d.nested(t)
		if err != nil {
			return nil, err
		}
		out[fmt.Sprint(id)] = v
	}
}

// DecodeMessage decodes a Thrift Compact message of any shape.
func DecodeMessage(b []byte) (*Reply, error) {
	d := &decoder{b: b}
	if p, err := d.byte(); err != nil || p != 0x82 {
		return nil, errors.New("not a Thrift Compact message")
	}
	vt, err := d.byte()
	if err != nil {
		return nil, err
	}
	seq, err := d.uvarint()
	if err != nil {
		return nil, err
	}
	name, err := d.bytes()
	if err != nil {
		return nil, err
	}
	body, err := d.structure()
	if err != nil {
		return nil, err
	}
	typ := map[byte]string{msgCall: "call", msgReply: "reply", msgException: "exception"}[vt>>5]
	if typ == "" {
		typ = fmt.Sprint(vt >> 5)
	}
	return &Reply{Method: string(name), Type: typ, Seq: int32(uint32(seq)), Body: body}, nil
}

// stringsIn returns every string in a decoded value, depth first.
func stringsIn(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, e := range v {
			out = append(out, stringsIn(e)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, e := range v {
			out = append(out, stringsIn(e)...)
		}
		return out
	}
	return nil
}
