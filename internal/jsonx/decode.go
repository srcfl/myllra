package jsonx

import (
	"cmp"
	"encoding"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// DecodeError is a body or argument that does not fit its type, worded as serde_json words it
// ("missing field `text` at line 1 column 2", "unknown field `x`, expected one of `a`, `b`",
// "invalid type: string \"x\", expected i64"). Line and column are 0 when serde gives none
// (serde_json::from_value, as the MCP tools use, and serde_urlencoded, as DecodeQuery uses).
type DecodeError struct {
	Message string
	Line    int
	Column  int
	// Syntax is true for a body that is no JSON at all, as opposed to JSON of the wrong shape:
	// serde_json's Category::Syntax and Category::Eof.
	Syntax bool
}

// Error is the text serde_json's Display gives: the message, and " at line L column C" when the
// error has a position.
func (e *DecodeError) Error() string {
	if e.Line == 0 {
		return e.Message
	}
	return e.Message + " at line " + strconv.Itoa(e.Line) + " column " + strconv.Itoa(e.Column)
}

// DecodeOptions are the serde attributes of the type being read.
type DecodeOptions struct {
	// DenyUnknown is #[serde(deny_unknown_fields)]. It holds for the struct being read, not for
	// the structs inside it, as the attribute in Rust sits on one type.
	DenyUnknown bool
}

// DecodeStrict reads data into v by serde's rules, as serde_json::from_slice does: a field is
// required unless it is a pointer or tagged `serde:"default"`, types must match exactly (no
// string for a number), a later duplicate of a field is an error, and anything after the value
// but whitespace is an error. A failure is a *DecodeError with serde_json's text and position,
// found in the same order serde_json finds it (it reads as it parses, so a wrong type early in
// the body wins over broken syntax later).
//
// v is a non-nil pointer. What it may point to, and the Rust type each stands for:
//
//   - bool, the sized ints and floats (int and uint are i64 and u64), string;
//   - a pointer (Option<T>), a slice (Vec<T>), a map with string keys (BTreeMap<String, T>);
//   - a struct (a derived struct; its Go name is the Rust name, which serde prints in "expected
//     struct PostRequest"); a struct may also be read from an array, field by field, as serde
//     allows; a pointer field stands for #[serde(default)] Option<T>, as on every request type,
//     and may be left out of either form (a bare Option<T> may not be left out of an array);
//   - time.Time (DateTime<Utc>, read as chrono reads it; see ParseTime);
//   - Value (serde_json::Value: any JSON);
//   - any other type with UnmarshalText: an enum of unit variants, read from "name" or
//     {"name": null}; an error UnmarshalText returns is taken as serde's text ("unknown
//     variant …") and gets the position serde_json gives it.
//
// Before a struct is read, it is set to its zero value and, if it is a Defaulter, given its
// defaults. json.Unmarshaler is not used: the rules here replace it.
func DecodeStrict(data []byte, v any, opts DecodeOptions) error {
	target, err := targetOf(v)
	if err != nil {
		return err
	}
	d := &jsonDecoder{data: data, depth: recursionLimit}
	if err := decodeInto(d, target, opts.DenyUnknown); err != nil {
		return err
	}
	return d.end()
}

// DecodeValue is serde_json::from_value: v as a Value, read into dst, with error texts that carry
// no position. Objects are read in sorted key order, as serde_json's Map without preserve_order
// holds them, so of two bad fields the one first in byte order is named. The MCP tools read
// their arguments this way.
func DecodeValue(src Value, dst any, opts DecodeOptions) error {
	target, err := targetOf(dst)
	if err != nil {
		return err
	}
	return decodeInto(valueSource{src}, target, opts.DenyUnknown)
}

func targetOf(v any) (reflect.Value, error) {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return reflect.Value{}, fmt.Errorf("jsonx: decode needs a non-nil pointer, not %T", v)
	}
	return rv.Elem(), nil
}

// ---- what a reader offers ---------------------------------------------------------------

// source is serde's Deserializer as the readers here see it. jsonDecoder reads bytes as
// serde_json's Deserializer<SliceRead> does; valueSource reads a Value as serde_json's Value
// deserializer does. Each method takes the text of what is expected ("a string", "struct X"),
// for the invalid type error, and a visit function standing for serde's Visitor; an error the
// visitor returns without a position gets one where serde_json gives it one.
type source interface {
	decodeBool(exp string) (bool, error)
	decodeNumber(exp string, visit func(Number) error) error
	decodeString(exp string, visit func(string) error) error
	// decodeOption reads null as false. For anything else it reads nothing and is true: the
	// value is then read from the same source.
	decodeOption() (bool, error)
	decodeSeq(exp string, visit func(seqAccess) error) error
	decodeMap(exp string, visit func(mapAccess) error) error
	// decodeStruct reads an object with visitMap or, as serde allows, an array with visitSeq.
	decodeStruct(exp string, visitMap func(mapAccess) error, visitSeq func(seqAccess) error) error
	decodeAny() (Value, error)
	ignore() error
	// decodeEnum reads an enum of unit variants, as "name" or {"name": null}; visit reads the
	// name.
	decodeEnum(visit func(string) error) error
}

// seqAccess hands out the elements of an array, each as a source to read it from.
type seqAccess interface {
	next() (source, bool, error)
}

// mapAccess hands out the keys of an object, and after each key the source of its value.
type mapAccess interface {
	nextKey() (string, bool, error)
	value() (source, error)
}

// ---- serde's error texts ----------------------------------------------------------------

// dataError is an error from a visitor: no position yet.
func dataError(message string) *DecodeError { return &DecodeError{Message: message} }

func invalidType(unexpected, exp string) error {
	return dataError("invalid type: " + unexpected + ", expected " + exp)
}

func invalidValue(unexpected, exp string) error {
	return dataError("invalid value: " + unexpected + ", expected " + exp)
}

func invalidLength(n int, exp string) error {
	return dataError("invalid length " + strconv.Itoa(n) + ", expected " + exp)
}

func missingField(name string) error { return dataError("missing field `" + name + "`") }

func duplicateField(name string) error { return dataError("duplicate field `" + name + "`") }

func unknownField(name string, expected []string) error {
	if len(expected) == 0 {
		return dataError("unknown field `" + name + "`, there are no fields")
	}
	return dataError("unknown field `" + name + "`, expected " + oneOf(expected))
}

// oneOf is serde's OneOf: `a`, `a` or `b`, one of `a`, `b`, `c`.
func oneOf(names []string) string {
	switch len(names) {
	case 1:
		return "`" + names[0] + "`"
	case 2:
		return "`" + names[0] + "` or `" + names[1] + "`"
	}
	var b strings.Builder
	b.WriteString("one of ")
	for i, n := range names {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("`" + n + "`")
	}
	return b.String()
}

// The Unexpected values as serde_json prints them (its JsonUnexpected: null for the unit, and
// floats as it writes them).
const (
	unexpNull = "null"
	unexpSeq  = "sequence"
	unexpMap  = "map"
)

func unexpBool(b bool) string { return "boolean `" + strconv.FormatBool(b) + "`" }

func unexpStr(s string) string { return "string " + RustDebugString(s) }

func unexpNumber(n Number) string {
	switch n.kind {
	case numPosInt:
		return "integer `" + strconv.FormatUint(n.u, 10) + "`"
	case numNegInt:
		return "integer `" + strconv.FormatInt(n.i, 10) + "`"
	}
	return "floating point `" + FormatFloat(n.f) + "`"
}

// The texts of what the Rust types expect, from their Visitor::expecting.
const (
	expBool   = "a boolean"
	expString = "a string"
	expSeq    = "a sequence"
	expMap    = "a map"
	expTime   = "an RFC 3339 formatted date and time string"
	// An enum: the variant's name, the () of a unit variant written as {"name": null}, and
	// what the Value deserializer takes for an enum.
	expVariant     = "variant identifier"
	expUnit        = "unit"
	expStringOrMap = "string or map"
	expSingleKey   = "map with a single key"
)

// ---- reading into Go values -------------------------------------------------------------

var (
	valueType           = reflect.TypeFor[Value]()
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
	defaulterType       = reflect.TypeFor[Defaulter]()
)

// decodeInto reads one value from src into v, which can be set. deny is
// #[serde(deny_unknown_fields)] for the struct v is or points to.
func decodeInto(src source, v reflect.Value, deny bool) error {
	t := v.Type()
	switch {
	case t == valueType:
		val, err := src.decodeAny()
		if err != nil {
			return err
		}
		v.Set(reflect.ValueOf(val))
		return nil
	case t == timeType:
		return src.decodeString(expTime, func(s string) error {
			at, err := ParseTime(s)
			if err != nil {
				return dataError(err.Error())
			}
			v.Set(reflect.ValueOf(at))
			return nil
		})
	case t.Kind() == reflect.Pointer:
		present, err := src.decodeOption()
		if err != nil {
			return err
		}
		if !present {
			v.SetZero()
			return nil
		}
		p := reflect.New(t.Elem())
		if err := decodeInto(src, p.Elem(), deny); err != nil {
			return err
		}
		v.Set(p)
		return nil
	case reflect.PointerTo(t).Implements(textUnmarshalerType):
		return src.decodeEnum(func(s string) error {
			if err := v.Addr().Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(s)); err != nil {
				return dataError(err.Error())
			}
			return nil
		})
	}
	switch t.Kind() {
	case reflect.Bool:
		b, err := src.decodeBool(expBool)
		if err != nil {
			return err
		}
		v.SetBool(b)
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		exp, bits := rustIntName(t)
		return src.decodeNumber(exp, func(n Number) error {
			i, err := signedFrom(n, bits, exp)
			if err == nil {
				v.SetInt(i)
			}
			return err
		})
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		exp, bits := rustIntName(t)
		return src.decodeNumber(exp, func(n Number) error {
			u, err := unsignedFrom(n, bits, exp)
			if err == nil {
				v.SetUint(u)
			}
			return err
		})
	case reflect.Float32, reflect.Float64:
		exp := "f64"
		if t.Kind() == reflect.Float32 {
			exp = "f32"
		}
		return src.decodeNumber(exp, func(n Number) error {
			v.SetFloat(n.Float64())
			return nil
		})
	case reflect.String:
		return src.decodeString(expString, func(s string) error {
			v.SetString(s)
			return nil
		})
	case reflect.Slice:
		return src.decodeSeq(expSeq, func(seq seqAccess) error {
			items := reflect.MakeSlice(t, 0, 0)
			for {
				sub, ok, err := seq.next()
				if err != nil {
					return err
				}
				if !ok {
					break
				}
				item := reflect.New(t.Elem()).Elem()
				if err := decodeInto(sub, item, false); err != nil {
					return err
				}
				items = reflect.Append(items, item)
			}
			v.Set(items)
			return nil
		})
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return fmt.Errorf("jsonx: cannot decode a map keyed by %s", t.Key())
		}
		return src.decodeMap(expMap, func(m mapAccess) error {
			out := reflect.MakeMap(t)
			for {
				key, ok, err := m.nextKey()
				if err != nil {
					return err
				}
				if !ok {
					break
				}
				sub, err := m.value()
				if err != nil {
					return err
				}
				item := reflect.New(t.Elem()).Elem()
				if err := decodeInto(sub, item, false); err != nil {
					return err
				}
				out.SetMapIndex(reflect.ValueOf(key).Convert(t.Key()), item)
			}
			v.Set(out)
			return nil
		})
	case reflect.Struct:
		return decodeStruct(src, v, deny)
	}
	return fmt.Errorf("jsonx: cannot decode into a %s", t)
}

// rustIntName is the Rust type a Go integer kind stands for, as serde names it in "expected
// i64", and its size in bits.
func rustIntName(t reflect.Type) (string, int) {
	bits := t.Bits()
	prefix := "i"
	switch t.Kind() {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		prefix = "u"
	}
	return prefix + strconv.Itoa(bits), bits
}

// signedFrom is serde's integer visitor for i8 to i64: a number of another kind is an invalid
// type (a float) or an invalid value (an integer that does not fit).
func signedFrom(n Number, bits int, exp string) (int64, error) {
	lo, hi := int64(-1)<<(bits-1), int64(1)<<(bits-1)-1
	switch n.kind {
	case numPosInt:
		if n.u <= uint64(hi) {
			return int64(n.u), nil
		}
	case numNegInt:
		if n.i >= lo {
			return n.i, nil
		}
	default:
		return 0, invalidType(unexpNumber(n), exp)
	}
	return 0, invalidValue(unexpNumber(n), exp)
}

// unsignedFrom is serde's integer visitor for u8 to u64.
func unsignedFrom(n Number, bits int, exp string) (uint64, error) {
	hi := uint64(1)<<bits - 1
	if bits == 64 {
		hi = ^uint64(0)
	}
	switch n.kind {
	case numPosInt:
		if n.u <= hi {
			return n.u, nil
		}
	case numNegInt:
	default:
		return 0, invalidType(unexpNumber(n), exp)
	}
	return 0, invalidValue(unexpNumber(n), exp)
}

// structPlan is a struct type as serde's derive sees it: its name and its fields in order.
type structPlan struct {
	name   string
	fields []fieldPlan
	byName map[string]int
	names  []string
	// seqExpected is what an array that is too short was expected to be.
	seqExpected string
}

type fieldPlan struct {
	name  string
	index []int
	// optional: a pointer (Option<T>) or `serde:"default"`; it may be left out.
	optional bool
}

var planCache sync.Map // reflect.Type -> *structPlan

func planOf(t reflect.Type) (*structPlan, error) {
	if cached, ok := planCache.Load(t); ok {
		return cached.(*structPlan), nil
	}
	p := &structPlan{name: t.Name(), byName: map[string]int{}}
	if err := p.collect(t, nil); err != nil {
		return nil, err
	}
	plural := "s"
	if len(p.fields) == 1 {
		plural = ""
	}
	p.seqExpected = fmt.Sprintf("struct %s with %d element%s", p.name, len(p.fields), plural)
	planCache.Store(t, p)
	return p, nil
}

func (p *structPlan) collect(t reflect.Type, prefix []int) error {
	for _, f := range fieldsOf(t) {
		index := append(append([]int(nil), prefix...), f.index)
		sf := t.Field(f.index)
		if f.embedded {
			if sf.Type.Kind() == reflect.Pointer {
				return fmt.Errorf("jsonx: cannot decode the embedded pointer %s in %s", sf.Name, t)
			}
			if err := p.collect(sf.Type, index); err != nil {
				return err
			}
			continue
		}
		if _, dup := p.byName[f.name]; dup {
			return fmt.Errorf("jsonx: %s has two fields named %q", t, f.name)
		}
		p.byName[f.name] = len(p.fields)
		p.names = append(p.names, f.name)
		p.fields = append(p.fields, fieldPlan{
			name:     f.name,
			index:    index,
			optional: f.hasDefault || sf.Type.Kind() == reflect.Pointer,
		})
	}
	return nil
}

// decodeStruct is what serde's derive generates: visit_map, which takes the fields in any order
// and then names the first required one that is missing, and visit_seq, which takes them in
// order.
func decodeStruct(src source, v reflect.Value, deny bool) error {
	plan, err := planOf(v.Type())
	if err != nil {
		return err
	}
	v.SetZero()
	if reflect.PointerTo(v.Type()).Implements(defaulterType) {
		v.Addr().Interface().(Defaulter).SetDefaults()
	}
	visitMap := func(m mapAccess) error {
		seen := make([]bool, len(plan.fields))
		for {
			key, ok, err := m.nextKey()
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			i, known := plan.byName[key]
			if !known {
				if deny {
					return unknownField(key, plan.names)
				}
				sub, err := m.value()
				if err != nil {
					return err
				}
				if err := sub.ignore(); err != nil {
					return err
				}
				continue
			}
			if seen[i] {
				return duplicateField(key)
			}
			seen[i] = true
			sub, err := m.value()
			if err != nil {
				return err
			}
			if err := decodeInto(sub, v.FieldByIndex(plan.fields[i].index), false); err != nil {
				return err
			}
		}
		for i, f := range plan.fields {
			if !seen[i] && !f.optional {
				return missingField(f.name)
			}
		}
		return nil
	}
	visitSeq := func(seq seqAccess) error {
		for i, f := range plan.fields {
			sub, ok, err := seq.next()
			if err != nil {
				return err
			}
			if !ok {
				if f.optional {
					continue
				}
				return invalidLength(i, plan.seqExpected)
			}
			if err := decodeInto(sub, v.FieldByIndex(f.index), false); err != nil {
				return err
			}
		}
		return nil
	}
	return src.decodeStruct("struct "+plan.name, visitMap, visitSeq)
}

// ---- reading a Value: serde_json::from_value --------------------------------------------

type valueSource struct{ v Value }

func (s valueSource) unexpected() string {
	switch x := s.v.v.(type) {
	case nil:
		return unexpNull
	case bool:
		return unexpBool(x)
	case Number:
		return unexpNumber(x)
	case string:
		return unexpStr(x)
	case []Value:
		return unexpSeq
	}
	return unexpMap
}

func (s valueSource) decodeBool(exp string) (bool, error) {
	if b, ok := s.v.v.(bool); ok {
		return b, nil
	}
	return false, invalidType(s.unexpected(), exp)
}

func (s valueSource) decodeNumber(exp string, visit func(Number) error) error {
	if n, ok := s.v.v.(Number); ok {
		return visit(n)
	}
	return invalidType(s.unexpected(), exp)
}

func (s valueSource) decodeString(exp string, visit func(string) error) error {
	if str, ok := s.v.v.(string); ok {
		return visit(str)
	}
	return invalidType(s.unexpected(), exp)
}

func (s valueSource) decodeOption() (bool, error) { return !s.v.IsNull(), nil }

func (s valueSource) decodeSeq(exp string, visit func(seqAccess) error) error {
	items, ok := s.v.v.([]Value)
	if !ok {
		return invalidType(s.unexpected(), exp)
	}
	return visitArray(items, visit)
}

func (s valueSource) decodeMap(exp string, visit func(mapAccess) error) error {
	members, ok := s.v.v.(map[string]Value)
	if !ok {
		return invalidType(s.unexpected(), exp)
	}
	return visitObject(members, visit)
}

func (s valueSource) decodeStruct(exp string, visitMap func(mapAccess) error, visitSeq func(seqAccess) error) error {
	switch x := s.v.v.(type) {
	case []Value:
		return visitArray(x, visitSeq)
	case map[string]Value:
		return visitObject(x, visitMap)
	}
	return invalidType(s.unexpected(), exp)
}

func (s valueSource) decodeAny() (Value, error) { return s.v, nil }

func (s valueSource) ignore() error { return nil }

// decodeEnum is Value's deserialize_enum: a string, or an object of one member whose value is
// the variant's content, null for a unit variant.
func (s valueSource) decodeEnum(visit func(string) error) error {
	switch x := s.v.v.(type) {
	case string:
		return visit(x)
	case map[string]Value:
		if len(x) != 1 {
			return invalidValue(unexpMap, expSingleKey)
		}
		for name, content := range x {
			if err := visit(name); err != nil {
				return err
			}
			if !content.IsNull() {
				return invalidType(valueSource{content}.unexpected(), expUnit)
			}
		}
		return nil
	}
	return invalidType(s.unexpected(), expStringOrMap)
}

// visitArray is serde_json's visit_array: the visitor must take every element.
func visitArray(items []Value, visit func(seqAccess) error) error {
	seq := &valueSeq{items: items}
	if err := visit(seq); err != nil {
		return err
	}
	if seq.pos < len(items) {
		return invalidLength(len(items), "fewer elements in array")
	}
	return nil
}

// visitObject is serde_json's Map::deserialize_any: members in sorted key order, and the visitor
// must take every one.
func visitObject(members map[string]Value, visit func(mapAccess) error) error {
	m := &valueMap{members: members, keys: sortedKeys(members)}
	if err := visit(m); err != nil {
		return err
	}
	if m.pos < len(m.keys) {
		return invalidLength(len(m.keys), "fewer elements in map")
	}
	return nil
}

type valueSeq struct {
	items []Value
	pos   int
}

func (q *valueSeq) next() (source, bool, error) {
	if q.pos >= len(q.items) {
		return nil, false, nil
	}
	q.pos++
	return valueSource{q.items[q.pos-1]}, true, nil
}

type valueMap struct {
	members map[string]Value
	keys    []string
	pos     int
}

func (m *valueMap) nextKey() (string, bool, error) {
	if m.pos >= len(m.keys) {
		return "", false, nil
	}
	m.pos++
	return m.keys[m.pos-1], true, nil
}

func (m *valueMap) value() (source, error) {
	return valueSource{m.members[m.keys[m.pos-1]]}, nil
}

// ---- Rust's Debug for str ---------------------------------------------------------------

// RustDebugString writes s as Rust's {:?} writes a str, which is how serde quotes a string in
// "invalid type: string \"x\"": in double quotes, with \" \\ \n \r \t \0 escaped, and every
// character that is not printable, and every grapheme extender, as \u{hex}, by Rust 1.95's
// Unicode tables.
func RustDebugString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case 0:
			b.WriteString(`\0`)
		default:
			if rustEscapes(r) {
				b.WriteString(`\u{` + strconv.FormatInt(int64(r), 16) + `}`)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// rustEscapes reports whether Rust's Debug writes r as \u{…}: a character Rust 1.95's tables call
// not printable (a control or format character, a separator other than the space, a private or
// unassigned one) or grapheme extending (a combining mark and the like).
func rustEscapes(r rune) bool {
	if r >= 0x20 && r < 0x7f {
		return false
	}
	i, _ := slices.BinarySearchFunc(rustEscapedRanges[:], r, func(span [2]rune, r rune) int {
		return cmp.Compare(span[1], r)
	})
	return i < len(rustEscapedRanges) && rustEscapedRanges[i][0] <= r
}

func sortedKeys(m map[string]Value) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
