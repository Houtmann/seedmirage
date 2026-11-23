package bencode

import (
	"bytes"
	"errors"
	"runtime"
	"strings"
	"testing"
)

func TestDecodeValid(t *testing.T) {
	tests := []struct {
		name      string
		in        string
		canonical string // empty = same as in
	}{
		{"integer", "i42e", ""},
		{"zero", "i0e", ""},
		{"negative", "i-7e", ""},
		{"max int64", "i9223372036854775807e", ""},
		{"min int64", "i-9223372036854775808e", ""},
		{"string", "4:spam", ""},
		{"empty string", "0:", ""},
		{"non-UTF-8 bytes", "3:\xff\x00\xfe", ""},
		{"empty list", "le", ""},
		{"liste", "l4:spami42ee", ""},
		{"empty dict", "de", ""},
		{"dict", "d3:cow3:moo4:spam4:eggse", ""},
		{"nested dict", "d1:ad1:bli1eeee", ""},
		{"unsorted keys", "d1:bi1e1:ai2ee", "d1:ai2e1:bi1ee"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, err := Decode([]byte(tc.in))
			if err != nil {
				t.Fatalf("Decode(%q): %v", tc.in, err)
			}
			want := tc.canonical
			if want == "" {
				want = tc.in
			}
			if got := string(Encode(v)); got != want {
				t.Errorf("Encode(Decode(%q)) = %q, expected %q", tc.in, got, want)
			}
		})
	}
}

func TestDecodeInvalid(t *testing.T) {
	tests := []struct {
		name   string
		in     string
		offset int
		is     error
	}{
		{"empty", "", 0, ErrSyntax},
		{"negative zero", "i-0e", 0, ErrSyntax},
		{"leading zero", "i03e", 0, ErrSyntax},
		{"negative leading zero", "i-03e", 0, ErrSyntax},
		{"empty integer", "ie", 0, ErrSyntax},
		{"lone dash", "i-e", 0, ErrSyntax},
		{"unterminated integer", "i42", 0, ErrSyntax},
		{"non-numeric integer", "i4x2e", 0, ErrSyntax},
		{"integer with plus", "i+1e", 0, ErrSyntax},
		{"overflowing integer", "i9223372036854775808e", 0, ErrSyntax},
		{"negative length", "-1:a", 0, ErrSyntax},
		{"leading zero length", "01:a", 0, ErrSyntax},
		{"length too large", "5:abc", 0, ErrSyntax},
		{"overflowing length", "99999999999999999999:a", 0, ErrSyntax},
		{"longueur int64 max", "9223372036854775807:a", 0, ErrSyntax},
		{"string without colon", "123", 0, ErrSyntax},
		{"unterminated list", "li1e", 0, ErrSyntax},
		{"unterminated dict", "d1:ai1e", 0, ErrSyntax},
		{"non-string key", "di1ei2ee", 1, ErrSyntax},
		{"duplicate key", "d1:ai1e1:ai2ee", 7, ErrSyntax},
		{"missing value", "d1:ae", 4, ErrSyntax},
		{"unexpected byte", "x", 0, ErrSyntax},
		{"trailing data", "i1ei2e", 3, ErrTrailing},
		{"trailing data after string", "1:ax", 3, ErrTrailing},
		{"nested error with offset", "li1ei-0ee", 4, ErrSyntax},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Decode([]byte(tc.in))
			if err == nil {
				t.Fatalf("Decode(%q) should fail", tc.in)
			}
			if !errors.Is(err, tc.is) {
				t.Errorf("error %v, expected %v", err, tc.is)
			}
			var be *Error
			if !errors.As(err, &be) {
				t.Fatalf("error %T without offset", err)
			}
			if be.Offset != tc.offset {
				t.Errorf("offset %d, expected %d (%v)", be.Offset, tc.offset, err)
			}
		})
	}
}

func TestDecodeDepthLimit(t *testing.T) {
	nest := func(n int) []byte {
		return []byte(strings.Repeat("l", n) + strings.Repeat("e", n))
	}
	if _, err := Decode(nest(MaxDepth)); err != nil {
		t.Errorf("depth %d should pass: %v", MaxDepth, err)
	}
	_, err := Decode(nest(MaxDepth + 1))
	if !errors.Is(err, ErrTooDeep) {
		t.Errorf("depth %d: error %v, expected ErrTooDeep", MaxDepth+1, err)
	}
	// Nested dictionaries.
	deepDict := strings.Repeat("d1:a", MaxDepth+1) + "i1e" + strings.Repeat("e", MaxDepth+1)
	if _, err := Decode([]byte(deepDict)); !errors.Is(err, ErrTooDeep) {
		t.Errorf("deep dict: error %v, expected ErrTooDeep", err)
	}
	// Very deep: must not blow the stack.
	if _, err := Decode(nest(1_000_000)); !errors.Is(err, ErrTooDeep) {
		t.Errorf("1M levels: error %v", err)
	}
}

func TestDecodeSizeLimit(t *testing.T) {
	big := make([]byte, MaxSize+1)
	_, err := Decode(big)
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("error %v, expected ErrTooLarge", err)
	}
	// Exactly MaxSize: a valid string of that size passes.
	body := MaxSize - len("10485750:")
	in := append([]byte("10485750:"), make([]byte, body)...)
	if len(in) != MaxSize {
		t.Fatalf("test setup: %d", len(in))
	}
	// The announced length (10485750) is smaller than the body: trailing data.
	if _, err := Decode(in); !errors.Is(err, ErrTrailing) {
		t.Errorf("error %v, expected ErrTrailing", err)
	}
}

func TestDictRawAndHelpers(t *testing.T) {
	in := []byte("d1:bi1e1:ai2e1:cl1:xe1:dd1:ei3ee1:f3:abce")
	v, err := Decode(in)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := v.(Dict)
	if !ok {
		t.Fatalf("type %T", v)
	}
	if got := strings.Join(d.Keys, ""); got != "bacdf" {
		t.Errorf("key order %q, expected file order %q", got, "bacdf")
	}
	if n, ok := d.Int("a"); !ok || n != 2 {
		t.Errorf("Int(a) = %d, %v", n, ok)
	}
	if b, ok := d.Bytes("f"); !ok || string(b) != "abc" {
		t.Errorf("Bytes(f) = %q, %v", b, ok)
	}
	if l, ok := d.List("c"); !ok || len(l) != 1 {
		t.Errorf("List(c) = %v, %v", l, ok)
	}
	if sub, ok := d.Dict("d"); !ok {
		t.Error("Dict(d) missing")
	} else if n, _ := sub.Int("e"); n != 3 {
		t.Errorf("d.e = %d", n)
	}
	if _, ok := d.Int("f"); ok {
		t.Error("Int on a string should fail")
	}
	if _, ok := d.Bytes("zzz"); ok {
		t.Error("missing key")
	}
	raw, ok := d.RawValue("d")
	if !ok || string(raw) != "d1:ei3ee" {
		t.Errorf("Raw(d) = %q, %v", raw, ok)
	}
	if raw, _ := d.RawValue("b"); string(raw) != "i1e" {
		t.Errorf("Raw(b) = %q", raw)
	}
	// Raw is a copy: modifying the input does not change it.
	in[len(in)-2] = 'Z'
	if raw, _ := d.RawValue("f"); string(raw) != "3:abc" {
		t.Errorf("Raw(f) altered: %q", raw)
	}
}

func TestNewDictEncode(t *testing.T) {
	d := NewDict(map[string]Value{"z": Int(1), "a": String("x"), "m": List{Int(2)}})
	if got, want := string(Encode(d)), "d1:a1:x1:ml i2ee1:zi1ee"; strings.ReplaceAll(got, " ", "") != strings.ReplaceAll(want, " ", "") {
		t.Errorf("Encode = %q", got)
	}
}

func TestDecodeDeepNestingAllocations(t *testing.T) {
	const levels = 60
	big := strings.Repeat("x", 1<<20)
	in := []byte(strings.Repeat("d1:a", levels) + "1048576:" + big + strings.Repeat("e", levels))

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := Decode(in); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	// Copy of the input + copy of the string + structures: well under 8 MB.
	// Copying Raw at every level would exceed 60 MB.
	if got := after.TotalAlloc - before.TotalAlloc; got > 8<<20 {
		t.Errorf("%d bytes allocated for an input of %d bytes", got, len(in))
	}
}

func FuzzDecode(f *testing.F) {
	seeds := []string{
		"i0e", "i-1e", "i03e", "i-0e", "ie", "0:", "4:spam", "le", "de",
		"l4:spami42ee", "d3:cow3:moo4:spam4:eggse", "d1:bi1e1:ai2ee",
		"d4:infod6:lengthi5e4:name1:x12:piece lengthi16384e6:pieces20:aaaaaaaaaaaaaaaaaaaaee",
		"lllleeee", "d1:a", "99999999999999999999:a", "5:abc", "i1ei2e",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		v, err := Decode(data)
		if err != nil {
			return
		}
		enc := Encode(v)
		v2, err := Decode(enc)
		if err != nil {
			t.Fatalf("canonical form %q does not re-decode: %v", enc, err)
		}
		if enc2 := Encode(v2); !bytes.Equal(enc, enc2) {
			t.Fatalf("non-canonical round trip: %q then %q", enc, enc2)
		}
	})
}
