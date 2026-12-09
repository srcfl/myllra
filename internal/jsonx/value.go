package jsonx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Value is serde_json::Value: null, a bool, a Number, a string, an array or an object. Objects
// keep no order of their own: they are written with their keys sorted, as serde_json does without
// the preserve_order feature. The zero Value is null.
type Value struct {
	v any // nil | bool | Number | string | []Value | map[string]Value
}

// Number is a serde_json number: an unsigned or signed 64-bit integer, or a float, depending on
// how it was written. It prints back the same way serde_json prints it.
type Number struct {
	kind numberKind
	u    uint64
	i    int64
	f    float64
}

type numberKind uint8

const (
	numPosInt numberKind = iota
	numNegInt
	numFloat
)

// Null, Bool, Int, Uint, Float, Str, Array and Object build values.
func Null() Value                     { return Value{} }
func Bool(b bool) Value               { return Value{v: b} }
func Str(s string) Value              { return Value{v: s} }
func Array(items ...Value) Value      { return Value{v: append([]Value{}, items...)} }
func Object(m map[string]Value) Value { return Value{v: copyMap(m)} }
func Float(f float64) Value           { return Value{v: Number{kind: numFloat, f: f}} }
func Uint(u uint64) Value             { return Value{v: Number{kind: numPosInt, u: u}} }
func copyMap(m map[string]Value) map[string]Value {
	out := make(map[string]Value, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Int builds an integer; a non-negative one is held as unsigned, as serde_json does.
func Int(i int64) Value {
	if i >= 0 {
		return Value{v: Number{kind: numPosInt, u: uint64(i)}}
	}
	return Value{v: Number{kind: numNegInt, i: i}}
}

// IsNull reports whether v is null.
func (v Value) IsNull() bool { return v.v == nil }

// AsString returns the string v holds.
func (v Value) AsString() (string, bool) { s, ok := v.v.(string); return s, ok }

// AsBool returns the bool v holds.
func (v Value) AsBool() (bool, bool) { b, ok := v.v.(bool); return b, ok }

// AsArray returns the items v holds.
func (v Value) AsArray() ([]Value, bool) { a, ok := v.v.([]Value); return a, ok }

// AsObject returns the members v holds. The map is v's own: do not change it.
func (v Value) AsObject() (map[string]Value, bool) { m, ok := v.v.(map[string]Value); return m, ok }

// AsNumber returns the number v holds.
func (v Value) AsNumber() (Number, bool) { n, ok := v.v.(Number); return n, ok }

// Get returns the member key of an object, or null.
func (v Value) Get(key string) Value {
	if m, ok := v.v.(map[string]Value); ok {
		return m[key]
	}
	return Value{}
}

// AsI64 is serde_json's Value::as_i64.
func (v Value) AsI64() (int64, bool) {
	n, ok := v.v.(Number)
	if !ok {
		return 0, false
	}
	return n.Int64()
}

// AsU64 is serde_json's Value::as_u64.
func (v Value) AsU64() (uint64, bool) {
	n, ok := v.v.(Number)
	if !ok || n.kind != numPosInt {
		return 0, false
	}
	return n.u, true
}

// AsF64 is serde_json's Value::as_f64: any number, as a float.
func (v Value) AsF64() (float64, bool) {
	n, ok := v.v.(Number)
	if !ok {
		return 0, false
	}
	return n.Float64(), true
}

// Int64 returns the number as an i64 when it is an integer that fits.
func (n Number) Int64() (int64, bool) {
	switch n.kind {
	case numPosInt:
		if n.u <= math.MaxInt64 {
			return int64(n.u), true
		}
	case numNegInt:
		return n.i, true
	}
	return 0, false
}

// Float64 returns the number as a float.
func (n Number) Float64() float64 {
	switch n.kind {
	case numPosInt:
		return float64(n.u)
	case numNegInt:
		return float64(n.i)
	}
	return n.f
}

// IsFloat reports whether serde_json would hold the number as an f64.
func (n Number) IsFloat() bool { return n.kind == numFloat }

func (n Number) String() string {
	switch n.kind {
	case numPosInt:
		return strconv.FormatUint(n.u, 10)
	case numNegInt:
		return strconv.FormatInt(n.i, 10)
	}
	return FormatFloat(n.f)
}

// MarshalJSON writes v compactly with sorted keys: serde_json::to_string of a Value.
func (v Value) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	v.write(&buf)
	return buf.Bytes(), nil
}

func (v Value) write(buf *bytes.Buffer) {
	switch x := v.v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case Number:
		buf.WriteString(x.String())
	case string:
		writeString(buf, x)
	case []Value:
		buf.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			item.write(buf)
		}
		buf.WriteByte(']')
	case map[string]Value:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, strings.Compare)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeString(buf, k)
			buf.WriteByte(':')
			x[k].write(buf)
		}
		buf.WriteByte('}')
	}
}

// String is the compact JSON text of v.
func (v Value) String() string {
	b, _ := v.MarshalJSON()
	return string(b)
}

// UnmarshalJSON reads JSON as serde_json reads it into a Value: an integer that fits u64 (or i64
// when negative) stays an integer, every other number is an f64, an object's later duplicate
// key wins, and arrays and objects nest at most 127 deep (serde_json's recursion limit, as
// DecodeStrict has it).
func (v *Value) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	parsed, err := readValue(dec, recursionLimit)
	if err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing characters")
	}
	*v = parsed
	return nil
}

// Parse reads one JSON document into a Value.
func Parse(data []byte) (Value, error) {
	var v Value
	err := v.UnmarshalJSON(data)
	return v, err
}

// errRecursionLimit is a document nested deeper than readValue reads.
var errRecursionLimit = errors.New("jsonx: " + codeRecursionLimit)

// readValue reads the next value from dec. depth is serde_json's remaining_depth, counted as
// jsonDecoder.enter counts it: the 128th array or object inside another is refused. Each level
// is a call of its own, so without the limit a body of nothing but [ would take a stack as deep
// as it is long.
func readValue(dec *json.Decoder, depth int) (Value, error) {
	tok, err := dec.Token()
	if err != nil {
		return Value{}, err
	}
	switch t := tok.(type) {
	case nil:
		return Value{}, nil
	case bool:
		return Value{v: t}, nil
	case string:
		return Value{v: t}, nil
	case json.Number:
		n, err := ParseNumber(string(t))
		if err != nil {
			return Value{}, err
		}
		return Value{v: n}, nil
	case json.Delim:
		if t == '[' || t == '{' {
			if depth--; depth == 0 {
				return Value{}, errRecursionLimit
			}
		}
		switch t {
		case '[':
			items := []Value{}
			for dec.More() {
				item, err := readValue(dec, depth)
				if err != nil {
					return Value{}, err
				}
				items = append(items, item)
			}
			if _, err := dec.Token(); err != nil {
				return Value{}, err
			}
			return Value{v: items}, nil
		case '{':
			members := map[string]Value{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return Value{}, err
				}
				key, _ := kt.(string)
				item, err := readValue(dec, depth)
				if err != nil {
					return Value{}, err
				}
				members[key] = item
			}
			if _, err := dec.Token(); err != nil {
				return Value{}, err
			}
			return Value{v: members}, nil
		}
	}
	return Value{}, fmt.Errorf("jsonx: unexpected %v", tok)
}

// ParseNumber reads a JSON number literal as serde_json does.
func ParseNumber(lit string) (Number, error) {
	if !strings.ContainsAny(lit, ".eE") {
		if strings.HasPrefix(lit, "-") {
			if i, err := strconv.ParseInt(lit, 10, 64); err == nil {
				return Number{kind: numNegInt, i: i}, nil
			}
		} else if u, err := strconv.ParseUint(lit, 10, 64); err == nil {
			return Number{kind: numPosInt, u: u}, nil
		}
	}
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil || math.IsInf(f, 0) {
		return Number{}, errors.New("number out of range")
	}
	return Number{kind: numFloat, f: f}, nil
}

// ValueOf is serde_json::to_value: x written with Marshal and read back, so objects become
// sorted maps.
func ValueOf(x any) (Value, error) {
	b, err := Marshal(x)
	if err != nil {
		return Value{}, err
	}
	return Parse(b)
}
