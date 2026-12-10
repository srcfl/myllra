package keeper

// Reading keeper.toml the way the Rust build did, with serde derive and the toml crate (0.8), so
// that a mistake in the file gets the same message: unknown and missing fields, wrong types,
// numbers out of range, and the toml crate's own texts for enums and dates.
//
// BurntSushi/toml parses the text. What it gives back is walked here against the fields each
// table declares, in the order the file wrote its keys: serde stops at the first problem in that
// order, and a Go map no longer knows it.

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/srcfl/myllra/internal/bridge"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// tomlField is one field of a table: its name, whether it has no serde default (a missing one is
// then an error), and how its value is read.
type tomlField struct {
	name     string
	required bool
	read     tomlRead
}

// tomlRead reads one value into its field. at is where the value sits in the document, nil
// inside an array, where the order of keys is not known.
type tomlRead func(d *tomlDoc, at *tomlPlace, v any) error

// tomlTable is a struct that lists its fields, in the order Rust declares them.
type tomlTable interface{ tomlFields() []tomlField }

// tomlDoc is a parsed document, with the keys of each table in the order they were written.
type tomlDoc struct {
	order map[string][]string
}

// tomlPlace is the path of keys from the root to a table.
type tomlPlace struct{ path []string }

func (p *tomlPlace) child(key string) *tomlPlace {
	if p == nil {
		return nil
	}
	return &tomlPlace{append(slices.Clip(p.path), key)}
}

func (p *tomlPlace) id() string { return strings.Join(p.path, "\x00") }

// readTOML reads text into root, whose Rust type is called name.
func readTOML(text, name string, root tomlTable) error {
	var tree map[string]any
	md, err := toml.Decode(text, &tree)
	if err != nil {
		var perr toml.ParseError
		if errors.As(err, &perr) {
			return errors.New(tomlParseMessage(text, perr))
		}
		return err
	}
	d := &tomlDoc{order: map[string][]string{}}
	seen := map[string]bool{}
	for _, key := range md.Keys() {
		for i := range key {
			parent, id := (&tomlPlace{key[:i]}).id(), (&tomlPlace{key[:i+1]}).id()
			if !seen[id] {
				seen[id] = true
				d.order[parent] = append(d.order[parent], key[i])
			}
		}
	}
	return readStruct(name, root.tomlFields())(d, &tomlPlace{}, tree)
}

// keysOf is the keys of table m in document order. Inside an array the order is not known, and
// the keys come sorted.
func (d *tomlDoc) keysOf(at *tomlPlace, m map[string]any) []string {
	keys := make([]string, 0, len(m))
	if at != nil {
		for _, k := range d.order[at.id()] {
			if _, ok := m[k]; ok {
				keys = append(keys, k)
			}
		}
	}
	if len(keys) < len(m) {
		var rest []string
		for k := range m {
			if !slices.Contains(keys, k) {
				rest = append(rest, k)
			}
		}
		slices.Sort(rest)
		keys = append(keys, rest...)
	}
	return keys
}

// tomlDatetimeField is the one key of the map the toml crate hands serde for a date or time.
const tomlDatetimeField = "$__toml_private_datetime"

// readStruct reads a table into a struct by serde derive's rules, with deny_unknown_fields: the
// keys in document order, each known or an error, then a check for required fields. As serde
// allows, an array is read too, its items being the fields in order.
func readStruct(name string, fields []tomlField) tomlRead {
	field := func(key string) *tomlField {
		for i := range fields {
			if fields[i].name == key {
				return &fields[i]
			}
		}
		return nil
	}
	return func(d *tomlDoc, at *tomlPlace, v any) error {
		switch t := v.(type) {
		case map[string]any:
			seen := map[string]bool{}
			for _, key := range d.keysOf(at, t) {
				f := field(key)
				if f == nil {
					return unknownField(key, fields)
				}
				seen[key] = true
				if err := f.read(d, at.child(key), t[key]); err != nil {
					return err
				}
			}
			for _, f := range fields {
				if f.required && !seen[f.name] {
					return fmt.Errorf("missing field `%s`", f.name)
				}
			}
			return nil
		case []any:
			return readStructSeq(d, name, fields, t)
		case []map[string]any:
			items := make([]any, len(t))
			for i, m := range t {
				items[i] = m
			}
			return readStructSeq(d, name, fields, items)
		case time.Time:
			return unknownField(tomlDatetimeField, fields)
		default:
			return invalidType(v, "struct "+name)
		}
	}
}

// readStructSeq is serde derive's visit_seq: an item for each field in order; when the items
// run out, a field with a default keeps it and one without is an error. Items left over are
// not looked at.
func readStructSeq(d *tomlDoc, name string, fields []tomlField, items []any) error {
	for i, f := range fields {
		if i >= len(items) {
			if f.required {
				return fmt.Errorf("invalid length %d, expected struct %s with %d elements", i, name, len(fields))
			}
			continue
		}
		if err := f.read(d, nil, items[i]); err != nil {
			return err
		}
	}
	return nil
}

// readSection reads an optional table (Option<T> in Rust) that starts from its defaults.
func readSection[T tomlTable](dst *T, name string, fresh func() T) tomlRead {
	return func(d *tomlDoc, at *tomlPlace, v any) error {
		s := fresh()
		if err := readStruct(name, s.tomlFields())(d, at, v); err != nil {
			return err
		}
		*dst = s
		return nil
	}
}

func readBool(dst *bool) tomlRead {
	return func(_ *tomlDoc, _ *tomlPlace, v any) error {
		b, ok := v.(bool)
		if !ok {
			return invalidType(v, "a boolean")
		}
		*dst = b
		return nil
	}
}

func readString(dst *string) tomlRead {
	return func(_ *tomlDoc, _ *tomlPlace, v any) error {
		s, ok := v.(string)
		if !ok {
			return invalidType(v, "a string")
		}
		*dst = s
		return nil
	}
}

func readOptString(dst **string) tomlRead {
	return func(d *tomlDoc, at *tomlPlace, v any) error {
		var s string
		if err := readString(&s)(d, at, v); err != nil {
			return err
		}
		*dst = &s
		return nil
	}
}

func readStrings(dst *[]string) tomlRead {
	return func(_ *tomlDoc, _ *tomlPlace, v any) error {
		switch t := v.(type) {
		case []any:
			out := make([]string, 0, len(t))
			for _, item := range t {
				s, ok := item.(string)
				if !ok {
					return invalidType(item, "a string")
				}
				out = append(out, s)
			}
			*dst = out
			return nil
		case []map[string]any:
			// An array of tables, never empty: its first item is no string.
			return invalidType(t[0], "a string")
		default:
			return invalidType(v, "a sequence")
		}
	}
}

// readUnsigned reads an integer that must fit 0..=max; expected is the Rust type.
func readUnsigned(v any, expected string, max uint64) (uint64, error) {
	n, ok := v.(int64)
	if !ok {
		return 0, invalidType(v, expected)
	}
	if n < 0 || uint64(n) > max {
		return 0, fmt.Errorf("invalid value: %s, expected %s", tomlUnexpected(v), expected)
	}
	return uint64(n), nil
}

func readU32(dst *uint32) tomlRead {
	return func(_ *tomlDoc, _ *tomlPlace, v any) error {
		n, err := readUnsigned(v, "u32", math.MaxUint32)
		if err != nil {
			return err
		}
		*dst = uint32(n)
		return nil
	}
}

func readOptU64(dst **uint64) tomlRead {
	return func(_ *tomlDoc, _ *tomlPlace, v any) error {
		n, err := readUnsigned(v, "u64", math.MaxUint64)
		if err != nil {
			return err
		}
		*dst = &n
		return nil
	}
}

func readOptUsize(dst **int) tomlRead {
	return func(_ *tomlDoc, _ *tomlPlace, v any) error {
		n, err := readUnsigned(v, "usize", math.MaxInt)
		if err != nil {
			return err
		}
		i := int(n)
		*dst = &i
		return nil
	}
}

// adapterKinds are the variants of the Rust AdapterKind, in their order.
var adapterKinds = []string{
	string(bridge.AdapterExec), string(bridge.AdapterClaude), string(bridge.AdapterHerdr), string(bridge.AdapterAntigravity),
}

// readAdapter reads a unit enum as the toml crate does: a string, or a table with one key
// whose value is empty.
func readAdapter(dst *bridge.AdapterKind) tomlRead {
	variant := func(name string) error {
		if !slices.Contains(adapterKinds, name) {
			return fmt.Errorf("unknown variant `%s`, expected %s", name, oneOf(adapterKinds))
		}
		*dst = bridge.AdapterKind(name)
		return nil
	}
	return func(_ *tomlDoc, _ *tomlPlace, v any) error {
		switch t := v.(type) {
		case string:
			return variant(t)
		case map[string]any:
			if len(t) == 0 {
				return errors.New("wanted exactly 1 element, found 0 elements")
			}
			if len(t) > 1 {
				return errors.New("wanted exactly 1 element, more than 1 element")
			}
			for name, value := range t {
				if err := variant(name); err != nil {
					return err
				}
				return unitVariant(value)
			}
		}
		return errors.New("wanted string or table")
	}
}

// unitVariant is the toml crate's check on what a unit variant written as a table holds.
func unitVariant(v any) error {
	switch t := v.(type) {
	case map[string]any:
		if len(t) > 0 {
			return errors.New("expected empty table")
		}
	case []any:
		if len(t) > 0 {
			return errors.New("expected empty table")
		}
	case []map[string]any:
		return errors.New("expected empty array")
	default:
		return fmt.Errorf("expected table, found %s", tomlTypeName(v))
	}
	return nil
}

// tomlTypeName is the toml crate's name for the type of a value.
func tomlTypeName(v any) string {
	switch v.(type) {
	case string:
		return "string"
	case int64:
		return "integer"
	case float64:
		return "float"
	case bool:
		return "boolean"
	default:
		return "datetime"
	}
}

func invalidType(v any, expected string) error {
	return fmt.Errorf("invalid type: %s, expected %s", tomlUnexpected(v), expected)
}

// tomlUnexpected is serde's Unexpected for a value as the toml crate hands it over: a date or
// time comes as a map.
func tomlUnexpected(v any) string {
	switch t := v.(type) {
	case string:
		return "string " + rustcompat.Debug(t)
	case int64:
		return "integer `" + strconv.FormatInt(t, 10) + "`"
	case float64:
		return "floating point `" + rustFloat(t) + "`"
	case bool:
		return "boolean `" + strconv.FormatBool(t) + "`"
	case []any, []map[string]any:
		return "sequence"
	default:
		return "map"
	}
}

// rustFloat is a float as serde's Unexpected::Float shows it: Rust's Display, never an exponent,
// with ".0" when it would read as an integer.
func rustFloat(f float64) string {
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

func unknownField(key string, fields []tomlField) error {
	if len(fields) == 0 {
		return fmt.Errorf("unknown field `%s`, there are no fields", key)
	}
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = f.name
	}
	return fmt.Errorf("unknown field `%s`, expected %s", key, oneOf(names))
}

// oneOf is serde's list of what was expected.
func oneOf(names []string) string {
	switch len(names) {
	case 1:
		return "`" + names[0] + "`"
	case 2:
		return "`" + names[0] + "` or `" + names[1] + "`"
	}
	return "one of `" + strings.Join(names, "`, `") + "`"
}

// tomlParseMessage is the toml crate's message for a text that is no TOML, where it can be told:
// a key written twice and an integer out of range. Other syntax errors keep BurntSushi's words,
// since the two parsers fail at different places.
func tomlParseMessage(text string, perr toml.ParseError) string {
	msg := perr.Message
	if key, ok := strings.CutPrefix(msg, "Key '"); ok {
		if key, ok := strings.CutSuffix(key, "' has already been defined."); ok {
			parts := strings.Split(key, ".")
			where := "document root"
			if len(parts) > 1 {
				where = "table `" + strings.Join(parts[:len(parts)-1], ".") + "`"
			}
			out := fmt.Sprintf("duplicate key `%s` in %s", parts[len(parts)-1], where)
			if lines := strings.Split(text, "\n"); perr.Position.Line >= 1 && perr.Position.Line <= len(lines) &&
				strings.HasPrefix(strings.TrimSpace(lines[perr.Position.Line-1]), "[") {
				out = "invalid table header\n" + out
			}
			return out
		}
	}
	if n, ok := strings.CutSuffix(msg, " is out of range for int64"); ok {
		if strings.HasPrefix(n, "-") {
			return "number too small to fit in target type"
		}
		return "number too large to fit in target type"
	}
	return msg
}
