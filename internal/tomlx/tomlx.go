// Package tomlx reads TOML config files into Go values the way the Rust build read them with
// serde and the toml crate (0.8): which fields are required, which take a default, how enums
// are written, and the error texts. jsonx does the same for JSON.
//
// BurntSushi/toml parses the text; a syntax error is worded as it words it, which differs from
// the toml crate's wording. Everything after the parse is serde's: "missing field `name`",
// "unknown variant `x`, expected one of `a`, `b`", "invalid type: string \"x\", expected u32",
// in the order serde would meet them (document order, then missing fields).
//
// Struct tags: `toml:"name"` names a field (`toml:"-"` skips it). A pointer field is optional
// (Option<T>), a field tagged `serde:"default"` may be missing (#[serde(default)]), and any other
// field is required. A type with a SetDefaults method gets it called before it is read, for
// defaults that are not Go's zero value. Go's int and uint stand for Rust's usize.
package tomlx

import (
	"encoding"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/srcfl/myllra/internal/rustcompat"
)

// Options are the serde attributes that apply to every struct being read.
type Options struct {
	// DenyUnknown is #[serde(deny_unknown_fields)].
	DenyUnknown bool
}

// Error is a document that could not be read; Message is what the toml crate's
// Error::message() gave (the text without the line it points at).
type Error struct {
	Message string
	// Syntax is true for text that is not TOML at all, as opposed to TOML of the wrong shape.
	Syntax bool
}

func (e *Error) Error() string { return e.Message }

// Enum is a Rust enum of unit variants (#[serde(rename_all = "snake_case")] and the like),
// written as one of its names. Its Go type is a string type.
type Enum interface {
	// Variants are the names, in declaration order.
	Variants() []string
}

// Named gives the name serde reports for a struct ("expected struct RouteConfig"), when it is
// not the Go type's name.
type Named interface {
	SerdeName() string
}

// UnknownVariant is serde's text for a name that is none of variants.
func UnknownVariant(name string, variants []string) string {
	return fmt.Sprintf("unknown variant `%s`, expected %s", name, oneOf(variants))
}

// oneOf is serde's list of what was expected.
func oneOf(names []string) string {
	switch len(names) {
	case 0:
		return "there are no variants"
	case 1:
		return "`" + names[0] + "`"
	case 2:
		return "`" + names[0] + "` or `" + names[1] + "`"
	}
	return "one of `" + strings.Join(names, "`, `") + "`"
}

// Decode reads text into v, a pointer to a struct.
func Decode(text string, v any, opts Options) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() || rv.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("tomlx: Decode needs a pointer to a struct, not %T", v)
	}
	var doc map[string]any
	md, err := toml.Decode(text, &doc)
	if err != nil {
		var perr toml.ParseError
		if errors.As(err, &perr) {
			return &Error{Message: perr.Message, Syntax: true}
		}
		return &Error{Message: err.Error(), Syntax: true}
	}
	if err := redefined(md, doc); err != nil {
		return err
	}
	d := decoder{opts: opts, rank: map[string]int{}}
	for i, key := range md.Keys() {
		path := strings.Join(key, "\x00")
		if _, seen := d.rank[path]; !seen {
			d.rank[path] = i
		}
	}
	target := rv.Elem()
	if err := d.structFromMap(doc, "", target); err != nil {
		return &Error{Message: err.Error()}
	}
	return nil
}

// redefined finds a key that the toml crate refused and BurntSushi's parser lets through, and
// whose value the parse then dropped: a key given a value after dotted keys set keys below it
// ("a.b = 1" then "a = 2": the 2 is lost), or a value that is not a table extended by a dotted
// key ("x = [1]" then "x.y = 1": the array is lost). The spec forbids both; the texts are the
// toml crate's.
//
// md.Keys() has no array indexes, md.Type gives the type a key path was set to last, and neither
// records implicit tables. So a key whose path is set more than once (as in each element of an
// array of tables) is not looked at, and a table header after dotted keys ("a.b = 1" then "[a]")
// or an inline table extended by a dotted key still gets through.
func redefined(md toml.MetaData, doc map[string]any) error {
	keys := md.Keys()
	times := map[string]int{}
	for _, key := range keys {
		times[strings.Join(key, "\x00")]++
	}
	// element is which element of each array of tables the keys are in now.
	element := map[string]int{}
	var tables [][]string
	for i, key := range keys {
		path := strings.Join(key, "\x00")
		kind := md.Type(key...)
		if kind == "Hash" || kind == "ArrayHash" {
			if kind == "ArrayHash" {
				element[path]++
				for p := range element {
					if strings.HasPrefix(p, path+"\x00") {
						delete(element, p)
					}
				}
			}
			tables = append(tables, key)
			continue
		}
		if times[path] != 1 {
			continue
		}
		if _, lost := valueAt(doc, key, element).(map[string]any); !lost {
			continue
		}
		last := key[len(key)-1]
		for _, before := range keys[:i] {
			if len(before) > len(key) && slices.Equal(before[:len(key)], key) {
				return &Error{Syntax: true, Message: fmt.Sprintf("duplicate key `%s` in %s", last, tableText(tables, key))}
			}
		}
		return &Error{Syntax: true, Message: fmt.Sprintf(
			"dotted key `%s` attempted to extend non-table type (%s)", last, tomlTypeText(kind))}
	}
	return nil
}

// valueAt is the value at key in the elements of arrays of tables that element names; nil when
// an inline array is on the way.
func valueAt(doc map[string]any, key []string, element map[string]int) any {
	var at any = doc
	for i, part := range key {
		table, ok := at.(map[string]any)
		if !ok {
			return nil
		}
		at = table[part]
		if list, ok := at.([]map[string]any); ok {
			n := element[strings.Join(key[:i+1], "\x00")]
			if n < 1 || n > len(list) {
				return nil
			}
			at = list[n-1]
		}
	}
	return at
}

// tableText is how the toml crate names the table key is in: the last header that holds it.
func tableText(tables [][]string, key []string) string {
	for i := len(tables) - 1; i >= 0; i-- {
		t := tables[i]
		if len(t) < len(key) && slices.Equal(t, key[:len(t)]) {
			return "table `" + strings.Join(t, ".") + "`"
		}
	}
	return "document root"
}

// tomlTypeText is the toml crate's name for a value type BurntSushi names.
func tomlTypeText(kind string) string {
	switch kind {
	case "Bool":
		return "boolean"
	case "Datetime", "DatetimeLocal", "DateLocal", "TimeLocal":
		return "datetime"
	}
	return strings.ToLower(kind)
}

type decoder struct {
	opts Options
	// rank is where each key path (parts joined by NUL, no array indexes) first appears in
	// the document, so a table's keys are met in the order serde met them.
	rank map[string]int
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "\x00" + key
}

// ordered are the keys of a table at path in document order; keys the parser did not record
// come last, by name.
func (d *decoder) ordered(path string, m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		ra, oka := d.rank[join(path, a)]
		rb, okb := d.rank[join(path, b)]
		switch {
		case oka && okb:
			return ra - rb
		case oka:
			return -1
		case okb:
			return 1
		}
		return strings.Compare(a, b)
	})
	return keys
}

var (
	enumType      = reflect.TypeFor[Enum]()
	namedType     = reflect.TypeFor[Named]()
	unmarshalText = reflect.TypeFor[encoding.TextUnmarshaler]()
)

type defaulter interface{ SetDefaults() }

// value reads one TOML value into rv.
func (d *decoder) value(val any, path string, rv reflect.Value) error {
	t := rv.Type()
	if t.Kind() == reflect.Pointer {
		elem := reflect.New(t.Elem())
		if err := d.value(val, path, elem.Elem()); err != nil {
			return err
		}
		rv.Set(elem)
		return nil
	}
	if t.Implements(enumType) {
		return d.enum(val, rv)
	}
	if t.Kind() != reflect.Struct && reflect.PointerTo(t).Implements(unmarshalText) {
		s, ok := val.(string)
		if !ok {
			return invalidType(val, "a string")
		}
		return rv.Addr().Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(s))
	}
	switch t.Kind() {
	case reflect.Struct:
		switch x := val.(type) {
		case map[string]any:
			return d.structFromMap(x, path, rv)
		case time.Time:
			// toml hands serde a date as a map of one private key.
			return d.structFromMap(map[string]any{"$__toml_private_datetime": x.String()}, "\x01", rv)
		case []any:
			return d.structFromSeq(x, path, rv)
		case []map[string]any:
			seq := make([]any, len(x))
			for i, m := range x {
				seq[i] = m
			}
			return d.structFromSeq(seq, path, rv)
		}
		return invalidType(val, "struct "+structName(t))
	case reflect.Map:
		m, ok := val.(map[string]any)
		if !ok || t.Key().Kind() != reflect.String {
			return invalidType(val, "a map")
		}
		out := reflect.MakeMapWithSize(t, len(m))
		for _, k := range d.ordered(path, m) {
			elem := reflect.New(t.Elem()).Elem()
			if err := d.value(m[k], join(path, k), elem); err != nil {
				return err
			}
			out.SetMapIndex(reflect.ValueOf(k).Convert(t.Key()), elem)
		}
		rv.Set(out)
		return nil
	case reflect.Slice:
		var items []any
		switch x := val.(type) {
		case []any:
			items = x
		case []map[string]any:
			for _, m := range x {
				items = append(items, m)
			}
		default:
			return invalidType(val, "a sequence")
		}
		out := reflect.MakeSlice(t, len(items), len(items))
		for i, item := range items {
			if err := d.value(item, path, out.Index(i)); err != nil {
				return err
			}
		}
		rv.Set(out)
		return nil
	case reflect.String:
		s, ok := val.(string)
		if !ok {
			return invalidType(val, "a string")
		}
		rv.SetString(s)
		return nil
	case reflect.Bool:
		b, ok := val.(bool)
		if !ok {
			return invalidType(val, "a boolean")
		}
		rv.SetBool(b)
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return setInt(val, rv)
	case reflect.Float32, reflect.Float64:
		switch x := val.(type) {
		case int64:
			rv.SetFloat(float64(x))
		case float64:
			rv.SetFloat(x)
		default:
			return invalidType(val, rustInt(t.Kind()))
		}
		return nil
	}
	return fmt.Errorf("tomlx: cannot read into %s", t)
}

// field is one field of a struct as serde sees it.
type field struct {
	name     string
	index    int
	required bool
}

func fieldsOf(t reflect.Type) []field {
	var out []field
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		optional := f.Type.Kind() == reflect.Pointer || f.Tag.Get("serde") == "default"
		out = append(out, field{name: name, index: i, required: !optional})
	}
	return out
}

func structName(t reflect.Type) string {
	if t.Implements(namedType) {
		return reflect.Zero(t).Interface().(Named).SerdeName()
	}
	return t.Name()
}

// fresh sets rv to its type's defaults: zero, then SetDefaults when it has one.
func fresh(rv reflect.Value) {
	rv.SetZero()
	if df, ok := rv.Addr().Interface().(defaulter); ok {
		df.SetDefaults()
	}
}

// structFromMap is serde's visit_map for a derived struct: each key in document order, then the
// first required field that was missing.
func (d *decoder) structFromMap(m map[string]any, path string, rv reflect.Value) error {
	fresh(rv)
	fields := fieldsOf(rv.Type())
	seen := make([]bool, len(fields))
	for _, k := range d.ordered(path, m) {
		at := slices.IndexFunc(fields, func(f field) bool { return f.name == k })
		if at < 0 {
			if d.opts.DenyUnknown {
				return unknownField(k, fields)
			}
			continue
		}
		f := fields[at]
		if err := d.value(m[k], join(path, k), rv.Field(f.index)); err != nil {
			return err
		}
		seen[at] = true
	}
	for i, f := range fields {
		if f.required && !seen[i] {
			return fmt.Errorf("missing field `%s`", f.name)
		}
	}
	return nil
}

// structFromSeq is serde's visit_seq for a derived struct: the fields in order from an array.
func (d *decoder) structFromSeq(seq []any, path string, rv reflect.Value) error {
	fresh(rv)
	fields := fieldsOf(rv.Type())
	for i, f := range fields {
		if i >= len(seq) {
			if f.required {
				return fmt.Errorf("invalid length %d, expected struct %s with %d elements",
					i, structName(rv.Type()), len(fields))
			}
			continue
		}
		if err := d.value(seq[i], join(path, f.name), rv.Field(f.index)); err != nil {
			return err
		}
	}
	return nil
}

func unknownField(name string, fields []field) error {
	if len(fields) == 0 {
		return fmt.Errorf("unknown field `%s`, there are no fields", name)
	}
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = f.name
	}
	return fmt.Errorf("unknown field `%s`, expected %s", name, oneOf(names))
}

// enum is how toml hands serde an enum: a string names the variant; a table of exactly one key
// names it too, and a unit variant then wants that key's value empty.
func (d *decoder) enum(val any, rv reflect.Value) error {
	variants := reflect.Zero(rv.Type()).Interface().(Enum).Variants()
	pick := func(name string) error {
		if !slices.Contains(variants, name) {
			return errors.New(UnknownVariant(name, variants))
		}
		rv.SetString(name)
		return nil
	}
	switch x := val.(type) {
	case string:
		return pick(x)
	case map[string]any:
		switch len(x) {
		case 0:
			return errors.New("wanted exactly 1 element, found 0 elements")
		case 1:
		default:
			return errors.New("wanted exactly 1 element, more than 1 element")
		}
		for name, inner := range x {
			if err := pick(name); err != nil {
				return err
			}
			switch y := inner.(type) {
			case []map[string]any:
				if len(y) > 0 {
					return errors.New("expected empty array")
				}
			case []any:
				if len(y) > 0 {
					return errors.New("expected empty table")
				}
			case map[string]any:
				if len(y) > 0 {
					return errors.New("expected empty table")
				}
			default:
				return fmt.Errorf("expected table, found %s", tomlTypeName(inner))
			}
		}
		return nil
	}
	return errors.New("wanted string or table")
}

func setInt(val any, rv reflect.Value) error {
	want := rustInt(rv.Kind())
	n, ok := val.(int64)
	if !ok {
		return invalidType(val, want)
	}
	switch rv.Kind() {
	case reflect.Int:
		// usize
		if n < 0 || rv.OverflowInt(n) {
			return fmt.Errorf("invalid value: integer `%d`, expected %s", n, want)
		}
		rv.SetInt(n)
	case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if rv.OverflowInt(n) {
			return fmt.Errorf("invalid value: integer `%d`, expected %s", n, want)
		}
		rv.SetInt(n)
	default:
		if n < 0 || rv.OverflowUint(uint64(n)) {
			return fmt.Errorf("invalid value: integer `%d`, expected %s", n, want)
		}
		rv.SetUint(uint64(n))
	}
	return nil
}

// rustInt is the Rust name of a Go number kind, as serde's texts say it.
func rustInt(k reflect.Kind) string {
	switch k {
	case reflect.Int, reflect.Uint, reflect.Uintptr:
		return "usize"
	case reflect.Int8:
		return "i8"
	case reflect.Int16:
		return "i16"
	case reflect.Int32:
		return "i32"
	case reflect.Int64:
		return "i64"
	case reflect.Uint8:
		return "u8"
	case reflect.Uint16:
		return "u16"
	case reflect.Uint32:
		return "u32"
	case reflect.Uint64:
		return "u64"
	case reflect.Float32:
		return "f32"
	}
	return "f64"
}

// invalidType is serde's invalid_type error.
func invalidType(val any, expected string) error {
	return fmt.Errorf("invalid type: %s, expected %s", unexpected(val), expected)
}

// unexpected is serde's Unexpected for a TOML value.
func unexpected(val any) string {
	switch x := val.(type) {
	case string:
		return "string " + rustcompat.Debug(x)
	case int64:
		return "integer `" + strconv.FormatInt(x, 10) + "`"
	case float64:
		return "floating point `" + formatFloat(x) + "`"
	case bool:
		return "boolean `" + strconv.FormatBool(x) + "`"
	case []any, []map[string]any:
		return "sequence"
	}
	// Tables, and dates, which toml hands serde as a map.
	return "map"
}

// tomlTypeName is toml_edit's name for a value's type.
func tomlTypeName(val any) string {
	switch val.(type) {
	case string:
		return "string"
	case int64:
		return "integer"
	case float64:
		return "float"
	case bool:
		return "boolean"
	case time.Time:
		return "datetime"
	}
	return "value"
}

// formatFloat is serde's WithDecimalPoint: Rust's {} of an f64 (the shortest digits that read
// back, never an exponent) with ".0" added to a whole number; NaN, inf and -inf as they are.
func formatFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}
