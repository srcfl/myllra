package jsonx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Marshal writes v as serde_json::to_string would write the Rust value it stands for.
func Marshal(v any) ([]byte, error) {
	e := encoder{}
	if err := e.value(reflect.ValueOf(v)); err != nil {
		return nil, err
	}
	return e.buf.Bytes(), nil
}

// MarshalSorted writes v with the keys of every object sorted, as serde_json::to_value followed
// by to_string does without the preserve_order feature.
func MarshalSorted(v any) ([]byte, error) {
	e := encoder{sorted: true}
	if err := e.value(reflect.ValueOf(v)); err != nil {
		return nil, err
	}
	return e.buf.Bytes(), nil
}

// MarshalPretty is serde_json::to_string_pretty: Marshal, then two-space indentation.
func MarshalPretty(v any) ([]byte, error) {
	b, err := Marshal(v)
	if err != nil {
		return nil, err
	}
	return Pretty(b), nil
}

// Pretty indents compact JSON the way serde_json's PrettyFormatter does: two spaces, "key": value,
// [] and {} kept on one line, no newline at the end. It changes no string.
func Pretty(compact []byte) []byte {
	var out bytes.Buffer
	if err := json.Indent(&out, compact, "", "  "); err != nil {
		return compact
	}
	return out.Bytes()
}

// MustMarshal is Marshal for values that cannot fail (no channels, funcs or failing marshalers).
func MustMarshal(v any) []byte {
	b, err := Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

type encoder struct {
	buf    bytes.Buffer
	sorted bool
}

var (
	marshalerType = reflect.TypeFor[json.Marshaler]()
	timeType      = reflect.TypeFor[time.Time]()
)

func (e *encoder) value(v reflect.Value) error {
	if !v.IsValid() {
		e.buf.WriteString("null")
		return nil
	}
	t := v.Type()
	if t == timeType {
		e.buf.WriteByte('"')
		e.buf.WriteString(FormatTime(v.Interface().(time.Time)))
		e.buf.WriteByte('"')
		return nil
	}
	// A *time.Time has time.Time's MarshalJSON in its method set, which writes RFC3339Nano;
	// Option<DateTime<Utc>> is written as chrono writes it.
	if t.Kind() == reflect.Pointer && t.Elem() == timeType {
		if v.IsNil() {
			e.buf.WriteString("null")
			return nil
		}
		return e.value(v.Elem())
	}
	if t.Implements(marshalerType) && !(t.Kind() == reflect.Pointer && v.IsNil()) {
		return e.marshaler(v.Interface().(json.Marshaler))
	}
	if t.Kind() != reflect.Pointer && reflect.PointerTo(t).Implements(marshalerType) {
		if v.CanAddr() {
			return e.marshaler(v.Addr().Interface().(json.Marshaler))
		}
		p := reflect.New(t)
		p.Elem().Set(v)
		return e.marshaler(p.Interface().(json.Marshaler))
	}
	switch t.Kind() {
	case reflect.Bool:
		if v.Bool() {
			e.buf.WriteString("true")
		} else {
			e.buf.WriteString("false")
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		e.buf.WriteString(strconv.FormatInt(v.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		e.buf.WriteString(strconv.FormatUint(v.Uint(), 10))
	case reflect.Float32:
		e.buf.WriteString(FormatFloat(float64(float32(v.Float()))))
	case reflect.Float64:
		e.buf.WriteString(FormatFloat(v.Float()))
	case reflect.String:
		writeString(&e.buf, v.String())
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			e.buf.WriteString("null")
			return nil
		}
		return e.value(v.Elem())
	case reflect.Slice, reflect.Array:
		e.buf.WriteByte('[')
		for i := range v.Len() {
			if i > 0 {
				e.buf.WriteByte(',')
			}
			if err := e.value(v.Index(i)); err != nil {
				return err
			}
		}
		e.buf.WriteByte(']')
	case reflect.Map:
		return e.mapValue(v)
	case reflect.Struct:
		return e.structValue(v)
	default:
		return fmt.Errorf("jsonx: cannot write a %s", t)
	}
	return nil
}

func (e *encoder) marshaler(m json.Marshaler) error {
	b, err := m.MarshalJSON()
	if err != nil {
		return err
	}
	if e.sorted {
		var val Value
		if err := val.UnmarshalJSON(b); err != nil {
			return err
		}
		b, err = val.MarshalJSON()
		if err != nil {
			return err
		}
	}
	e.buf.Write(b)
	return nil
}

type member struct {
	key  string
	body []byte
}

func (e *encoder) writeObject(members []member) {
	if e.sorted {
		slices.SortStableFunc(members, func(a, b member) int { return strings.Compare(a.key, b.key) })
	}
	e.buf.WriteByte('{')
	for i, m := range members {
		if i > 0 {
			e.buf.WriteByte(',')
		}
		writeString(&e.buf, m.key)
		e.buf.WriteByte(':')
		e.buf.Write(m.body)
	}
	e.buf.WriteByte('}')
}

func (e *encoder) sub(v reflect.Value) ([]byte, error) {
	inner := encoder{sorted: e.sorted}
	if err := inner.value(v); err != nil {
		return nil, err
	}
	return inner.buf.Bytes(), nil
}

func (e *encoder) mapValue(v reflect.Value) error {
	type entry struct {
		key   string
		num   bool
		uns   bool
		ikey  int64
		ukey  uint64
		value reflect.Value
	}
	entries := make([]entry, 0, v.Len())
	iter := v.MapRange()
	for iter.Next() {
		k := iter.Key()
		en := entry{value: iter.Value()}
		switch k.Kind() {
		case reflect.String:
			en.key = k.String()
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			en.num, en.ikey, en.key = true, k.Int(), strconv.FormatInt(k.Int(), 10)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			en.num, en.uns, en.ukey, en.key = true, true, k.Uint(), strconv.FormatUint(k.Uint(), 10)
		default:
			return fmt.Errorf("jsonx: cannot write a map keyed by %s", k.Type())
		}
		entries = append(entries, en)
	}
	// A BTreeMap is ordered by its key type: numbers by value, text by bytes.
	slices.SortFunc(entries, func(a, b entry) int {
		if a.num && b.num {
			if a.uns || b.uns {
				return cmpOrdered(a.ukey, b.ukey)
			}
			return cmpOrdered(a.ikey, b.ikey)
		}
		return strings.Compare(a.key, b.key)
	})
	members := make([]member, 0, len(entries))
	for _, en := range entries {
		body, err := e.sub(en.value)
		if err != nil {
			return err
		}
		members = append(members, member{key: en.key, body: body})
	}
	sorted := e.sorted
	e.sorted = false // already in key order
	e.writeObject(members)
	e.sorted = sorted
	return nil
}

func cmpOrdered[T int64 | uint64](a, b T) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (e *encoder) structValue(v reflect.Value) error {
	var members []member
	if err := e.collectFields(v, &members); err != nil {
		return err
	}
	e.writeObject(members)
	return nil
}

func (e *encoder) collectFields(v reflect.Value, members *[]member) error {
	for _, f := range fieldsOf(v.Type()) {
		fv := v.Field(f.index)
		if f.embedded {
			if fv.Kind() == reflect.Pointer {
				if fv.IsNil() {
					continue
				}
				fv = fv.Elem()
			}
			if err := e.collectFields(fv, members); err != nil {
				return err
			}
			continue
		}
		if f.omitEmpty && isEmpty(fv) {
			continue
		}
		body, err := e.sub(fv)
		if err != nil {
			return err
		}
		*members = append(*members, member{key: f.name, body: body})
	}
	return nil
}

func isEmpty(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		return v.IsNil()
	case reflect.Slice, reflect.Map, reflect.String, reflect.Array:
		return v.Len() == 0
	case reflect.Bool:
		return !v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return v.Float() == 0
	}
	return false
}

// field is one struct field as jsonx sees it.
type field struct {
	index     int
	name      string
	omitEmpty bool
	embedded  bool
	// hasDefault is `serde:"default"`: the field may be missing when decoding.
	hasDefault bool
}

var fieldCache sync.Map // reflect.Type -> []field

// fieldsOf lists the fields of struct type t that JSON sees, in declaration order.
func fieldsOf(t reflect.Type) []field {
	if cached, ok := fieldCache.Load(t); ok {
		return cached.([]field)
	}
	var out []field
	for i := range t.NumField() {
		sf := t.Field(i)
		tag := sf.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if sf.Anonymous && name == "" {
			ft := sf.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				out = append(out, field{index: i, embedded: true})
				continue
			}
		}
		if !sf.IsExported() {
			continue
		}
		if name == "" {
			name = sf.Name
		}
		f := field{index: i, name: name}
		for _, o := range strings.Split(opts, ",") {
			if o == "omitempty" {
				f.omitEmpty = true
			}
		}
		serde := sf.Tag.Get("serde")
		f.hasDefault = serde == "default" || strings.HasPrefix(serde, "default,")
		out = append(out, f)
	}
	fieldCache.Store(t, out)
	return out
}

// writeString escapes as serde_json does: ", \ and the control characters below U+0020 only,
// with the short forms \b \t \n \f \r and lower-case hex for the rest. Everything else, U+2028,
// U+2029, <, > and & included, goes out as it is.
func writeString(buf *bytes.Buffer, s string) {
	const hex = "0123456789abcdef"
	buf.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				buf.WriteString(s[start:i])
				buf.WriteString("�")
				i += size
				start = i
				continue
			}
			i += size
			continue
		}
		if c >= 0x20 && c != '"' && c != '\\' {
			i++
			continue
		}
		buf.WriteString(s[start:i])
		switch c {
		case '"', '\\':
			buf.WriteByte('\\')
			buf.WriteByte(c)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			buf.WriteString(`\u00`)
			buf.WriteByte(hex[c>>4])
			buf.WriteByte(hex[c&0xf])
		}
		i++
		start = i
	}
	buf.WriteString(s[start:])
	buf.WriteByte('"')
}

// String returns s as a JSON string literal, escaped as serde_json does.
func String(s string) string {
	var buf bytes.Buffer
	writeString(&buf, s)
	return buf.String()
}

// FormatTime prints t as chrono prints a DateTime<Utc> through serde: RFC 3339 in UTC with Z, and
// 0, 3, 6 or 9 fractional digits, the fewest that hold the nanoseconds (SecondsFormat::AutoSi).
// A year past 9999 gets a plus sign, as chrono writes it.
func FormatTime(t time.Time) string {
	t = t.UTC()
	s := t.Format("2006-01-02T15:04:05")
	if t.Year() > 9999 {
		s = "+" + s
	}
	ns := t.Nanosecond()
	switch {
	case ns == 0:
	case ns%1_000_000 == 0:
		s += fmt.Sprintf(".%03d", ns/1_000_000)
	case ns%1_000 == 0:
		s += fmt.Sprintf(".%06d", ns/1_000)
	default:
		s += fmt.Sprintf(".%09d", ns)
	}
	return s + "Z"
}

// FormatFloat prints f as serde_json 1.0.157 does through zmij: the shortest digits that read
// back the same, "1.0" for a whole number, an exponent with its sign ("1e+16", "1.5e-7") outside
// 1e-5 to 1e16, and null for NaN and the infinities.
func FormatFloat(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "null"
	}
	if f == 0 {
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	sci := strconv.FormatFloat(f, 'e', -1, 64) // -d.ddde±XX
	neg := sci[0] == '-'
	if neg {
		sci = sci[1:]
	}
	mant, expText, _ := strings.Cut(sci, "e")
	digits := strings.Replace(mant, ".", "", 1)
	exp, _ := strconv.Atoi(expText)
	length := len(digits)
	kk := exp + 1 // 10^(kk-1) <= f < 10^kk
	k := kk - length
	var out string
	switch {
	case k >= 0 && kk <= 16:
		out = digits + strings.Repeat("0", k) + ".0"
	case kk > 0 && kk <= 16:
		out = digits[:kk] + "." + digits[kk:]
	case kk > -5 && kk <= 0:
		out = "0." + strings.Repeat("0", -kk) + digits
	case length == 1:
		out = digits + exponent(kk-1)
	default:
		out = digits[:1] + "." + digits[1:] + exponent(kk-1)
	}
	if neg {
		return "-" + out
	}
	return out
}

func exponent(e int) string {
	if e < 0 {
		return "e" + strconv.Itoa(e)
	}
	return "e+" + strconv.Itoa(e)
}
