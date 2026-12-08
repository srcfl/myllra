package jsonx

import (
	"encoding"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/srcfl/myllra/internal/rustcompat"
)

// DecodeQuery reads a URL query string into v, a pointer to a struct, as axum's Query extractor
// does: form_urlencoded::parse, serde_urlencoded and serde_path_to_error. The pairs are split at
// & and the first =, with + as a space, %XX decoded and bad UTF-8 replaced as Rust's
// from_utf8_lossy replaces it. Each value is text: a string field takes it as it is, a number
// or bool field parses it as Rust's FromStr does (so "+5" is 5 and "" is no number), a pointer
// field is set by any value, even an empty one. Unknown keys are skipped; a key given twice is
// an error.
//
// A failure is a *DecodeError with no position whose text is serde_path_to_error's: the field
// and a colon in front of an error in its value ("limit: invalid digit found in string"),
// nothing in front of an error about the whole ("missing field `to`").
func DecodeQuery(rawQuery string, v any) error {
	target, err := targetOf(v)
	if err != nil {
		return err
	}
	if target.Kind() != reflect.Struct {
		return fmt.Errorf("jsonx: DecodeQuery needs a pointer to a struct, not %T", v)
	}
	plan, err := planOf(target.Type())
	if err != nil {
		return err
	}
	target.SetZero()
	if reflect.PointerTo(target.Type()).Implements(defaulterType) {
		target.Addr().Interface().(Defaulter).SetDefaults()
	}
	seen := make([]bool, len(plan.fields))
	for _, pair := range ParseForm(rawQuery) {
		i, known := plan.byName[pair[0]]
		if !known {
			continue
		}
		if seen[i] {
			return duplicateField(pair[0])
		}
		seen[i] = true
		if err := decodePart(pair[1], target.FieldByIndex(plan.fields[i].index)); err != nil {
			if de, ok := err.(*DecodeError); ok {
				de.Message = pair[0] + ": " + de.Message
			}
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

// decodePart reads one value as serde_urlencoded's Part deserializer does.
func decodePart(text string, v reflect.Value) error {
	t := v.Type()
	switch {
	case t == valueType:
		v.Set(reflect.ValueOf(Str(text)))
		return nil
	case t == timeType:
		at, err := ParseTime(text)
		if err != nil {
			return dataError(err.Error())
		}
		v.Set(reflect.ValueOf(at))
		return nil
	case t.Kind() == reflect.Pointer:
		p := reflect.New(t.Elem())
		if err := decodePart(text, p.Elem()); err != nil {
			return err
		}
		v.Set(p)
		return nil
	case reflect.PointerTo(t).Implements(textUnmarshalerType):
		if err := v.Addr().Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(text)); err != nil {
			return dataError(err.Error())
		}
		return nil
	}
	switch t.Kind() {
	case reflect.String:
		v.SetString(text)
		return nil
	case reflect.Bool:
		switch text {
		case "true":
			v.SetBool(true)
		case "false":
			v.SetBool(false)
		default:
			return dataError("provided string was not `true` or `false`")
		}
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		i, err := ParseRustInt(text, t.Bits())
		if err != nil {
			return dataError(err.Error())
		}
		v.SetInt(i)
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		u, err := ParseRustUint(text, t.Bits())
		if err != nil {
			return dataError(err.Error())
		}
		v.SetUint(u)
		return nil
	case reflect.Float32, reflect.Float64:
		f, err := parseRustFloat(text)
		if err != nil {
			return dataError(err.Error())
		}
		v.SetFloat(f)
		return nil
	case reflect.Slice:
		return dataError("invalid type: " + unexpStr(text) + ", expected " + expSeq)
	case reflect.Map:
		return dataError("invalid type: " + unexpStr(text) + ", expected " + expMap)
	case reflect.Struct:
		return dataError("invalid type: " + unexpStr(text) + ", expected struct " + t.Name())
	}
	return fmt.Errorf("jsonx: cannot decode a query value into a %s", t)
}

// ---- Rust's FromStr for numbers ---------------------------------------------------------

// rustParseError is Rust's ParseIntError or ParseFloatError; its text is what Display gives.
type rustParseError string

func (e rustParseError) Error() string { return string(e) }

const (
	intEmpty        rustParseError = "cannot parse integer from empty string"
	intInvalidDigit rustParseError = "invalid digit found in string"
	intPosOverflow  rustParseError = "number too large to fit in target type"
	intNegOverflow  rustParseError = "number too small to fit in target type"
	floatEmpty      rustParseError = "cannot parse float from empty string"
	floatInvalid    rustParseError = "invalid float literal"
)

// ParseRustInt is Rust's FromStr for a signed integer of bits bits: an optional + or -, then
// ASCII digits only, read left to right, so a bad digit is named before an overflow after it.
func ParseRustInt(s string, bits int) (int64, error) {
	if s == "" {
		return 0, intEmpty
	}
	negative := false
	digits := s
	switch s[0] {
	case '+', '-':
		if len(s) == 1 {
			return 0, intInvalidDigit
		}
		negative, digits = s[0] == '-', s[1:]
	}
	lo, hi := int64(-1)<<(bits-1), int64(1)<<(bits-1)-1
	var n int64
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if c < '0' || c > '9' {
			return 0, intInvalidDigit
		}
		d := int64(c - '0')
		if negative {
			if n < lo/10 || n*10 < lo+d {
				return 0, intNegOverflow
			}
			n = n*10 - d
		} else {
			if n > (hi-d)/10 {
				return 0, intPosOverflow
			}
			n = n*10 + d
		}
	}
	return n, nil
}

// ParseRustUint is Rust's FromStr for an unsigned integer of bits bits: an optional +, then
// ASCII digits only; a - is a bad digit.
func ParseRustUint(s string, bits int) (uint64, error) {
	if s == "" {
		return 0, intEmpty
	}
	digits := s
	if s[0] == '+' || s[0] == '-' {
		if len(s) == 1 || s[0] == '-' {
			return 0, intInvalidDigit
		}
		digits = s[1:]
	}
	hi := uint64(math.MaxUint64) >> (64 - bits)
	var n uint64
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if c < '0' || c > '9' {
			return 0, intInvalidDigit
		}
		d := uint64(c - '0')
		if n > (hi-d)/10 {
			return 0, intPosOverflow
		}
		n = n*10 + d
	}
	return n, nil
}

// parseRustFloat is Rust's FromStr for f64: a decimal with an optional sign, fraction and
// exponent, or inf, infinity or nan in any case. Too large is infinity, not an error.
func parseRustFloat(s string) (float64, error) {
	if s == "" {
		return 0, floatEmpty
	}
	body := strings.TrimLeft(s[:1], "+-") + s[1:]
	switch strings.ToLower(body) {
	case "nan":
		return math.NaN(), nil
	case "inf", "infinity":
	default:
		if !rustDecimal(body) {
			return 0, floatInvalid
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil && !math.IsInf(f, 0) {
		return 0, floatInvalid
	}
	return f, nil
}

// rustDecimal reports whether s is digits, an optional fraction and an optional exponent, with
// at least one digit before the exponent.
func rustDecimal(s string) bool {
	i, digits := 0, 0
	for ; i < len(s) && isDigit(s[i]); i++ {
		digits++
	}
	if i < len(s) && s[i] == '.' {
		for i++; i < len(s) && isDigit(s[i]); i++ {
			digits++
		}
	}
	if digits == 0 {
		return false
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		start := i
		for ; i < len(s) && isDigit(s[i]); i++ {
		}
		if i == start {
			return false
		}
	}
	return i == len(s)
}

// ---- form_urlencoded --------------------------------------------------------------------

// ParseForm is form_urlencoded::parse: the name and value of each pair, in order. Empty pieces
// between & are skipped, a piece without = has the value "", + is a space, %XX is the byte it
// names (a % without two hex digits stays as it is), and bytes that are no UTF-8 become U+FFFD
// as String::from_utf8_lossy makes them.
func ParseForm(query string) [][2]string {
	var pairs [][2]string
	for _, piece := range strings.Split(query, "&") {
		if piece == "" {
			continue
		}
		name, value, _ := strings.Cut(piece, "=")
		pairs = append(pairs, [2]string{formDecode(name), formDecode(value)})
	}
	return pairs
}

func formDecode(s string) string {
	return rustcompat.Lossy(PercentDecode(strings.ReplaceAll(s, "+", " ")))
}

// EncodeForm is form_urlencoded::Serializer, the other way from ParseForm: each pair as
// name=value, both escaped by FormEscape, joined by &. It is how reqwest wrote a .form() body
// and a .query() string.
func EncodeForm(pairs [][2]string) string {
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(FormEscape(p[0]))
		b.WriteByte('=')
		b.WriteString(FormEscape(p[1]))
	}
	return b.String()
}

// FormEscape is form_urlencoded::byte_serialize: letters, digits and *-._ stay as they are, a
// space becomes +, and every other byte %XX.
func FormEscape(s string) string {
	const upperHex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '*', c == '-', c == '.', c == '_':
			b.WriteByte(c)
		case c == ' ':
			b.WriteByte('+')
		default:
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&15])
		}
	}
	return b.String()
}

// PercentDecode is percent_encoding::percent_decode: each % followed by two hex digits becomes
// that byte; anything else stays as it is.
func PercentDecode(s string) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := hexValue(s[i+1])
			lo, ok2 := hexValue(s[i+2])
			if ok1 && ok2 {
				out = append(out, hi<<4|lo)
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return out
}
