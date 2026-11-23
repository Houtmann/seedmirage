// Package bencode decodes and encodes the bencode format (BEP 3).
//
// Strings are raw bytes ([]byte), never UTF-8 strings. For each dictionary
// value, the decoder keeps the exact bytes as they appear in the input: this
// is required to compute the info_hash of a .torrent whose keys are not
// sorted.
package bencode

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strconv"
)

const (
	// MaxDepth is the maximum nesting depth (lists and dictionaries).
	MaxDepth = 64
	// MaxSize is the maximum size of an input to decode, in bytes.
	MaxSize = 10 << 20
)

// Sentinel errors, wrapped in *Error.
var (
	ErrSyntax   = errors.New("bencode: invalid syntax")
	ErrTooDeep  = errors.New("bencode: nesting too deep")
	ErrTooLarge = errors.New("bencode: input too large")
	ErrTrailing = errors.New("bencode: data after the root value")
)

// Error is a decoding error located by a byte offset.
type Error struct {
	Offset int
	Err    error
	Msg    string
}

func (e *Error) Error() string {
	if e.Msg == "" {
		return fmt.Sprintf("%v at offset %d", e.Err, e.Offset)
	}
	return fmt.Sprintf("%v at offset %d: %s", e.Err, e.Offset, e.Msg)
}

// Unwrap enables errors.Is(err, ErrSyntax) etc.
func (e *Error) Unwrap() error { return e.Err }

// Value is one of Int, String, List or Dict.
type Value interface{ isValue() }

// Int is a bencode integer.
type Int int64

// String is a bencode byte string.
type String []byte

// List is a bencode list.
type List []Value

// Dict is a bencode dictionary. Keys keeps the file order; Encode
// always emits sorted keys (canonical form).
type Dict struct {
	Keys   []string
	Values map[string]Value
	// Raw holds, for each key, the raw bytes of the value in the decoded
	// input (nil for a hand-built Dict). They are sub-slices of a single copy
	// of the input, shared by the whole tree: do not modify them.
	Raw map[string][]byte
}

func (Int) isValue()    {}
func (String) isValue() {}
func (List) isValue()   {}
func (Dict) isValue()   {}

// NewDict builds a Dict from a key -> value map.
func NewDict(m map[string]Value) Dict {
	d := Dict{Values: make(map[string]Value, len(m))}
	for k, v := range m {
		d.Keys = append(d.Keys, k)
		d.Values[k] = v
	}
	sort.Strings(d.Keys)
	return d
}

// Get returns the value of a key.
func (d Dict) Get(key string) (Value, bool) {
	v, ok := d.Values[key]
	return v, ok
}

// RawValue returns the raw bytes of a key's value (do not modify).
func (d Dict) RawValue(key string) ([]byte, bool) {
	r, ok := d.Raw[key]
	return r, ok
}

// Int returns the integer value of a key.
func (d Dict) Int(key string) (int64, bool) {
	v, ok := d.Values[key].(Int)
	return int64(v), ok
}

// Bytes returns the string value of a key.
func (d Dict) Bytes(key string) ([]byte, bool) {
	v, ok := d.Values[key].(String)
	return []byte(v), ok
}

// List returns the list value of a key.
func (d Dict) List(key string) (List, bool) {
	v, ok := d.Values[key].(List)
	return v, ok
}

// Dict returns the dictionary value of a key.
func (d Dict) Dict(key string) (Dict, bool) {
	v, ok := d.Values[key].(Dict)
	return v, ok
}

// Decode decodes a single root value; any extra data is an error.
func Decode(b []byte) (Value, error) {
	if len(b) > MaxSize {
		return nil, &Error{Offset: 0, Err: ErrTooLarge, Msg: fmt.Sprintf("%d bytes (max %d)", len(b), MaxSize)}
	}
	// A single copy of the input: Raw references sub-slices (no
	// copy per nesting level).
	p := &parser{b: append([]byte(nil), b...)}
	v, err := p.value(1)
	if err != nil {
		return nil, err
	}
	if p.pos != len(b) {
		return nil, &Error{Offset: p.pos, Err: ErrTrailing}
	}
	return v, nil
}

type parser struct {
	b   []byte
	pos int
}

func (p *parser) fail(off int, msg string) error {
	return &Error{Offset: off, Err: ErrSyntax, Msg: msg}
}

func (p *parser) value(depth int) (Value, error) {
	if p.pos >= len(p.b) {
		return nil, p.fail(p.pos, "unexpected end of data")
	}
	switch c := p.b[p.pos]; {
	case c == 'i':
		return p.integer()
	case c == 'l':
		return p.list(depth)
	case c == 'd':
		return p.dict(depth)
	case c >= '0' && c <= '9':
		return p.str()
	default:
		return nil, p.fail(p.pos, fmt.Sprintf("unexpected byte %q", c))
	}
}

func (p *parser) integer() (Value, error) {
	start := p.pos
	p.pos++ // 'i'
	end := bytes.IndexByte(p.b[p.pos:], 'e')
	if end < 0 {
		return nil, p.fail(start, "unterminated integer")
	}
	digits := p.b[p.pos : p.pos+end]
	if err := checkInt(digits); err != nil {
		return nil, p.fail(start, err.Error())
	}
	n, err := strconv.ParseInt(string(digits), 10, 64)
	if err != nil {
		return nil, p.fail(start, "integer out of range")
	}
	p.pos += end + 1
	return Int(n), nil
}

func checkInt(d []byte) error {
	s := d
	if len(s) > 0 && s[0] == '-' {
		s = s[1:]
		if len(s) > 0 && s[0] == '0' {
			return errors.New("negative zero or leading zero")
		}
	}
	if len(s) == 0 {
		return errors.New("empty integer")
	}
	if s[0] == '0' && len(s) > 1 {
		return errors.New("leading zero")
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return errors.New("non-numeric character")
		}
	}
	return nil
}

func (p *parser) str() (Value, error) {
	start := p.pos
	colon := bytes.IndexByte(p.b[p.pos:], ':')
	if colon < 0 {
		return nil, p.fail(start, "string length without ':'")
	}
	digits := p.b[p.pos : p.pos+colon]
	if len(digits) == 0 || (len(digits) > 1 && digits[0] == '0') {
		return nil, p.fail(start, "malformed string length")
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return nil, p.fail(start, "malformed string length")
		}
	}
	n, err := strconv.ParseInt(string(digits), 10, 64)
	if err != nil {
		return nil, p.fail(start, "string length out of range")
	}
	bodyStart := p.pos + colon + 1
	if n > int64(len(p.b)-bodyStart) {
		return nil, p.fail(start, "string length greater than remaining data")
	}
	end := bodyStart + int(n)
	out := make(String, int(n))
	copy(out, p.b[bodyStart:end])
	p.pos = end
	return out, nil
}

func (p *parser) list(depth int) (Value, error) {
	if depth > MaxDepth {
		return nil, &Error{Offset: p.pos, Err: ErrTooDeep}
	}
	start := p.pos
	p.pos++ // 'l'
	out := List{}
	for {
		if p.pos >= len(p.b) {
			return nil, p.fail(start, "unterminated list")
		}
		if p.b[p.pos] == 'e' {
			p.pos++
			return out, nil
		}
		v, err := p.value(depth + 1)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
}

func (p *parser) dict(depth int) (Value, error) {
	if depth > MaxDepth {
		return nil, &Error{Offset: p.pos, Err: ErrTooDeep}
	}
	start := p.pos
	p.pos++ // 'd'
	d := Dict{Values: map[string]Value{}, Raw: map[string][]byte{}}
	for {
		if p.pos >= len(p.b) {
			return nil, p.fail(start, "unterminated dictionary")
		}
		if p.b[p.pos] == 'e' {
			p.pos++
			return d, nil
		}
		keyOff := p.pos
		if c := p.b[p.pos]; c < '0' || c > '9' {
			return nil, p.fail(keyOff, "non-string dictionary key")
		}
		kv, err := p.str()
		if err != nil {
			return nil, err
		}
		key := string(kv.(String))
		if _, dup := d.Values[key]; dup {
			return nil, p.fail(keyOff, "duplicate key")
		}
		valStart := p.pos
		v, err := p.value(depth + 1)
		if err != nil {
			return nil, err
		}
		d.Keys = append(d.Keys, key)
		d.Values[key] = v
		d.Raw[key] = p.b[valStart:p.pos:p.pos]
	}
}

// Encode produces the canonical form (dictionary keys sorted by bytes).
// A nil value or one of unknown type emits no bytes.
func Encode(v Value) []byte {
	var buf bytes.Buffer
	encode(&buf, v)
	return buf.Bytes()
}

func encode(buf *bytes.Buffer, v Value) {
	switch x := v.(type) {
	case Int:
		buf.WriteByte('i')
		buf.WriteString(strconv.FormatInt(int64(x), 10))
		buf.WriteByte('e')
	case String:
		buf.WriteString(strconv.Itoa(len(x)))
		buf.WriteByte(':')
		buf.Write(x)
	case List:
		buf.WriteByte('l')
		for _, e := range x {
			encode(buf, e)
		}
		buf.WriteByte('e')
	case Dict:
		keys := make([]string, 0, len(x.Values))
		for k := range x.Values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('d')
		for _, k := range keys {
			buf.WriteString(strconv.Itoa(len(k)))
			buf.WriteByte(':')
			buf.WriteString(k)
			encode(buf, x.Values[k])
		}
		buf.WriteByte('e')
	}
}
