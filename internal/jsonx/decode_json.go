package jsonx

import (
	"math"
	"strconv"
	"unicode/utf8"
)

// jsonDecoder is serde_json's Deserializer over a byte slice (de.rs and read.rs, SliceRead),
// ported function by function so that every error comes out with the same text and position,
// and in the same order. It reads as it goes: nothing is parsed ahead of the visitor.
type jsonDecoder struct {
	data  []byte
	index int
	// depth is serde_json's remaining_depth: arrays and objects nest at most 127 deep.
	depth int
}

// recursionLimit is serde_json's: the 128th array or object nested in another is refused, by
// DecodeStrict and by Value's reader (readValue) alike.
const recursionLimit = 128

// serde_json's ErrorCode texts.
const (
	codeEofList          = "EOF while parsing a list"
	codeEofObject        = "EOF while parsing an object"
	codeEofString        = "EOF while parsing a string"
	codeEofValue         = "EOF while parsing a value"
	codeExpectedColon    = "expected `:`"
	codeExpectedListEnd  = "expected `,` or `]`"
	codeExpectedObjEnd   = "expected `,` or `}`"
	codeExpectedIdent    = "expected ident"
	codeExpectedValue    = "expected value"
	codeInvalidEscape    = "invalid escape"
	codeInvalidNumber    = "invalid number"
	codeNumberOutOfRange = "number out of range"
	codeInvalidUnicode   = "invalid unicode code point"
	codeControlChar      = "control character (\\u0000-\\u001F) found while parsing a string"
	codeKeyMustBeString  = "key must be a string"
	codeLoneSurrogate    = "lone leading surrogate in hex escape"
	codeTrailingComma    = "trailing comma"
	codeTrailingChars    = "trailing characters"
	codeUnexpectedEndHex = "unexpected end of hex escape"
	codeRecursionLimit   = "recursion limit exceeded"
)

// ---- position and errors ----------------------------------------------------------------

// positionOf is SliceRead::position_of_index: the line counts from 1, the column is the number of
// bytes since the start of the line.
func (d *jsonDecoder) positionOf(i int) (line, column int) {
	start := 0
	line = 1
	for j := 0; j < i; j++ {
		if d.data[j] == '\n' {
			start = j + 1
			line++
		}
	}
	return line, i - start
}

// error is serde_json's Deserializer::error: at the current index.
func (d *jsonDecoder) error(code string) error {
	line, col := d.positionOf(d.index)
	return &DecodeError{Message: code, Line: line, Column: col, Syntax: true}
}

// peekError is Deserializer::peek_error: one byte on, at most at the end.
func (d *jsonDecoder) peekError(code string) error {
	line, col := d.positionOf(min(len(d.data), d.index+1))
	return &DecodeError{Message: code, Line: line, Column: col, Syntax: true}
}

// fix is Deserializer::fix_position: an error from a visitor gets the current position.
func (d *jsonDecoder) fix(err error) error {
	if e, ok := err.(*DecodeError); ok && e.Line == 0 {
		e.Line, e.Column = d.positionOf(d.index)
	}
	return err
}

// ---- bytes ------------------------------------------------------------------------------

func (d *jsonDecoder) peek() (byte, bool) {
	if d.index < len(d.data) {
		return d.data[d.index], true
	}
	return 0, false
}

func (d *jsonDecoder) peekOrNull() byte {
	b, _ := d.peek()
	return b
}

func (d *jsonDecoder) eat() { d.index++ }

func (d *jsonDecoder) next() (byte, bool) {
	if d.index < len(d.data) {
		d.index++
		return d.data[d.index-1], true
	}
	return 0, false
}

func (d *jsonDecoder) nextOrNull() byte {
	b, _ := d.next()
	return b
}

func (d *jsonDecoder) parseWhitespace() (byte, bool) {
	for {
		b, ok := d.peek()
		if !ok {
			return 0, false
		}
		switch b {
		case ' ', '\n', '\t', '\r':
			d.eat()
		default:
			return b, true
		}
	}
}

// end is Deserializer::end: only whitespace may follow the value.
func (d *jsonDecoder) end() error {
	if _, ok := d.parseWhitespace(); ok {
		return d.peekError(codeTrailingChars)
	}
	return nil
}

func (d *jsonDecoder) parseIdent(ident string) error {
	for i := 0; i < len(ident); i++ {
		b, ok := d.next()
		if !ok {
			return d.error(codeEofValue)
		}
		if b != ident[i] {
			return d.error(codeExpectedIdent)
		}
	}
	return nil
}

// enter and leave are check_recursion!.
func (d *jsonDecoder) enter() error {
	d.depth--
	if d.depth == 0 {
		return d.peekError(codeRecursionLimit)
	}
	return nil
}

func (d *jsonDecoder) leave() { d.depth++ }

// ---- the Deserializer methods -----------------------------------------------------------

func (d *jsonDecoder) decodeBool(exp string) (bool, error) {
	peek, ok := d.parseWhitespace()
	if !ok {
		return false, d.peekError(codeEofValue)
	}
	switch peek {
	case 't':
		d.eat()
		if err := d.parseIdent("rue"); err != nil {
			return false, err
		}
		return true, nil
	case 'f':
		d.eat()
		if err := d.parseIdent("alse"); err != nil {
			return false, err
		}
		return false, nil
	}
	return false, d.fix(d.peekInvalidType(exp))
}

func (d *jsonDecoder) decodeNumber(exp string, visit func(Number) error) error {
	peek, ok := d.parseWhitespace()
	if !ok {
		return d.peekError(codeEofValue)
	}
	var err error
	switch {
	case peek == '-':
		d.eat()
		n, perr := d.parseInteger(false)
		if perr != nil {
			return perr
		}
		err = visit(n)
	case peek >= '0' && peek <= '9':
		n, perr := d.parseInteger(true)
		if perr != nil {
			return perr
		}
		err = visit(n)
	default:
		err = d.peekInvalidType(exp)
	}
	if err != nil {
		return d.fix(err)
	}
	return nil
}

func (d *jsonDecoder) decodeString(exp string, visit func(string) error) error {
	peek, ok := d.parseWhitespace()
	if !ok {
		return d.peekError(codeEofValue)
	}
	var err error
	if peek == '"' {
		d.eat()
		s, perr := d.parseStr()
		if perr != nil {
			return perr
		}
		err = visit(s)
	} else {
		err = d.peekInvalidType(exp)
	}
	if err != nil {
		return d.fix(err)
	}
	return nil
}

// decodeEnum is deserialize_enum for an enum of unit variants. "name" is read as a string;
// {"name": null} as the name, a colon, the unit and the closing brace; anything else is no
// value to serde_json here.
func (d *jsonDecoder) decodeEnum(visit func(string) error) error {
	peek, ok := d.parseWhitespace()
	if !ok {
		return d.peekError(codeEofValue)
	}
	switch peek {
	case '"':
		return d.decodeString(expVariant, visit)
	case '{':
		if err := d.enter(); err != nil {
			return err
		}
		d.eat()
		err := d.unitVariant(visit)
		d.leave()
		if err != nil {
			return err
		}
		switch b, ok := d.parseWhitespace(); {
		case !ok:
			return d.error(codeEofObject)
		case b != '}':
			return d.error(codeExpectedValue)
		}
		d.eat()
		return nil
	}
	return d.peekError(codeExpectedValue)
}

// unitVariant is VariantAccess: the name, read as a map key, a colon, then () as
// deserialize_unit reads it.
func (d *jsonDecoder) unitVariant(visit func(string) error) error {
	switch b, ok := d.parseWhitespace(); {
	case !ok:
		return d.peekError(codeEofObject)
	case b == '}':
		return d.peekError(codeExpectedValue)
	case b != '"':
		return d.peekError(codeKeyMustBeString)
	}
	d.eat()
	name, err := d.parseStr()
	if err != nil {
		return err
	}
	if err := visit(name); err != nil {
		return d.fix(err)
	}
	if err := d.parseObjectColon(); err != nil {
		return err
	}
	peek, ok := d.parseWhitespace()
	if !ok {
		return d.peekError(codeEofValue)
	}
	if peek != 'n' {
		return d.fix(d.peekInvalidType(expUnit))
	}
	d.eat()
	return d.parseIdent("ull")
}

func (d *jsonDecoder) decodeOption() (bool, error) {
	if b, ok := d.parseWhitespace(); ok && b == 'n' {
		d.eat()
		if err := d.parseIdent("ull"); err != nil {
			return false, err
		}
		return false, nil
	}
	return true, nil
}

func (d *jsonDecoder) decodeSeq(exp string, visit func(seqAccess) error) error {
	peek, ok := d.parseWhitespace()
	if !ok {
		return d.peekError(codeEofValue)
	}
	if peek != '[' {
		return d.fix(d.peekInvalidType(exp))
	}
	return d.fix(d.visitArray(visit))
}

func (d *jsonDecoder) decodeMap(exp string, visit func(mapAccess) error) error {
	peek, ok := d.parseWhitespace()
	if !ok {
		return d.peekError(codeEofValue)
	}
	if peek != '{' {
		return d.fix(d.peekInvalidType(exp))
	}
	return d.fix(d.visitObject(visit))
}

func (d *jsonDecoder) decodeStruct(exp string, visitMap func(mapAccess) error, visitSeq func(seqAccess) error) error {
	peek, ok := d.parseWhitespace()
	if !ok {
		return d.peekError(codeEofValue)
	}
	switch peek {
	case '[':
		return d.fix(d.visitArray(visitSeq))
	case '{':
		return d.fix(d.visitObject(visitMap))
	}
	return d.fix(d.peekInvalidType(exp))
}

// visitArray runs a visitor over the array that starts at the current byte, then reads its end
// even when the visitor failed (whose error wins), as serde_json does.
func (d *jsonDecoder) visitArray(visit func(seqAccess) error) error {
	if err := d.enter(); err != nil {
		return err
	}
	d.eat()
	err := visit(&jsonSeq{d: d, first: true})
	d.leave()
	endErr := d.endSeq()
	if err != nil {
		return err
	}
	return endErr
}

func (d *jsonDecoder) visitObject(visit func(mapAccess) error) error {
	if err := d.enter(); err != nil {
		return err
	}
	d.eat()
	err := visit(&jsonMap{d: d, first: true})
	d.leave()
	endErr := d.endMap()
	if err != nil {
		return err
	}
	return endErr
}

// decodeAny is deserialize_any with serde_json's ValueVisitor: any JSON into a Value; a later
// duplicate key wins.
func (d *jsonDecoder) decodeAny() (Value, error) {
	peek, ok := d.parseWhitespace()
	if !ok {
		return Value{}, d.peekError(codeEofValue)
	}
	var out Value
	var err error
	switch {
	case peek == 'n':
		d.eat()
		if err := d.parseIdent("ull"); err != nil {
			return Value{}, err
		}
		return Value{}, nil
	case peek == 't':
		d.eat()
		if err := d.parseIdent("rue"); err != nil {
			return Value{}, err
		}
		return Bool(true), nil
	case peek == 'f':
		d.eat()
		if err := d.parseIdent("alse"); err != nil {
			return Value{}, err
		}
		return Bool(false), nil
	case peek == '-':
		d.eat()
		n, err := d.parseInteger(false)
		if err != nil {
			return Value{}, err
		}
		return Value{v: n}, nil
	case peek >= '0' && peek <= '9':
		n, err := d.parseInteger(true)
		if err != nil {
			return Value{}, err
		}
		return Value{v: n}, nil
	case peek == '"':
		d.eat()
		s, err := d.parseStr()
		if err != nil {
			return Value{}, err
		}
		return Str(s), nil
	case peek == '[':
		err = d.visitArray(func(seq seqAccess) error {
			items := []Value{}
			for {
				sub, ok, err := seq.next()
				if err != nil {
					return err
				}
				if !ok {
					break
				}
				item, err := sub.decodeAny()
				if err != nil {
					return err
				}
				items = append(items, item)
			}
			out = Value{v: items}
			return nil
		})
	case peek == '{':
		err = d.visitObject(func(m mapAccess) error {
			members := map[string]Value{}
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
				item, err := sub.decodeAny()
				if err != nil {
					return err
				}
				members[key] = item
			}
			out = Value{v: members}
			return nil
		})
	default:
		err = d.peekError(codeExpectedValue)
	}
	if err != nil {
		return Value{}, d.fix(err)
	}
	return out, nil
}

func (d *jsonDecoder) ignore() error { return d.ignoreValue() }

// peekInvalidType reads the value that is there, to name it in the invalid type error.
func (d *jsonDecoder) peekInvalidType(exp string) error {
	var err error
	switch c := d.peekOrNull(); {
	case c == 'n':
		d.eat()
		if perr := d.parseIdent("ull"); perr != nil {
			return perr
		}
		err = invalidType(unexpNull, exp)
	case c == 't':
		d.eat()
		if perr := d.parseIdent("rue"); perr != nil {
			return perr
		}
		err = invalidType(unexpBool(true), exp)
	case c == 'f':
		d.eat()
		if perr := d.parseIdent("alse"); perr != nil {
			return perr
		}
		err = invalidType(unexpBool(false), exp)
	case c == '-':
		d.eat()
		n, perr := d.parseInteger(false)
		if perr != nil {
			return perr
		}
		err = invalidType(unexpNumber(n), exp)
	case c >= '0' && c <= '9':
		n, perr := d.parseInteger(true)
		if perr != nil {
			return perr
		}
		err = invalidType(unexpNumber(n), exp)
	case c == '"':
		d.eat()
		s, perr := d.parseStr()
		if perr != nil {
			return perr
		}
		err = invalidType(unexpStr(s), exp)
	case c == '[':
		err = invalidType(unexpSeq, exp)
	case c == '{':
		err = invalidType(unexpMap, exp)
	default:
		err = d.peekError(codeExpectedValue)
	}
	return d.fix(err)
}

func (d *jsonDecoder) parseObjectColon() error {
	b, ok := d.parseWhitespace()
	switch {
	case !ok:
		return d.peekError(codeEofObject)
	case b == ':':
		d.eat()
		return nil
	}
	return d.peekError(codeExpectedColon)
}

func (d *jsonDecoder) endSeq() error {
	b, ok := d.parseWhitespace()
	switch {
	case !ok:
		return d.peekError(codeEofList)
	case b == ']':
		d.eat()
		return nil
	case b == ',':
		d.eat()
		if b, ok := d.parseWhitespace(); ok && b == ']' {
			return d.peekError(codeTrailingComma)
		}
	}
	return d.peekError(codeTrailingChars)
}

func (d *jsonDecoder) endMap() error {
	b, ok := d.parseWhitespace()
	switch {
	case !ok:
		return d.peekError(codeEofObject)
	case b == '}':
		d.eat()
		return nil
	case b == ',':
		return d.peekError(codeTrailingComma)
	}
	return d.peekError(codeTrailingChars)
}

// ---- SeqAccess and MapAccess ------------------------------------------------------------

type jsonSeq struct {
	d     *jsonDecoder
	first bool
}

func (s *jsonSeq) next() (source, bool, error) {
	d := s.d
	peek, ok := d.parseWhitespace()
	switch {
	case !ok:
		return nil, false, d.peekError(codeEofList)
	case peek == ']':
		return nil, false, nil
	case s.first:
		s.first = false
		return d, true, nil
	case peek == ',':
		d.eat()
		b, ok := d.parseWhitespace()
		switch {
		case !ok:
			return nil, false, d.peekError(codeEofValue)
		case b == ']':
			return nil, false, d.peekError(codeTrailingComma)
		}
		return d, true, nil
	}
	return nil, false, d.peekError(codeExpectedListEnd)
}

type jsonMap struct {
	d     *jsonDecoder
	first bool
}

func (m *jsonMap) nextKey() (string, bool, error) {
	d := m.d
	peek, ok := d.parseWhitespace()
	switch {
	case !ok:
		return "", false, d.peekError(codeEofObject)
	case peek == '}':
		return "", false, nil
	case m.first:
		m.first = false
		if peek != '"' {
			return "", false, d.peekError(codeKeyMustBeString)
		}
	case peek == ',':
		d.eat()
		b, ok := d.parseWhitespace()
		switch {
		case !ok:
			return "", false, d.peekError(codeEofValue)
		case b == '}':
			return "", false, d.peekError(codeTrailingComma)
		case b != '"':
			return "", false, d.peekError(codeKeyMustBeString)
		}
	default:
		return "", false, d.peekError(codeExpectedObjEnd)
	}
	d.eat()
	key, err := d.parseStr()
	if err != nil {
		return "", false, err
	}
	return key, true, nil
}

func (m *jsonMap) value() (source, error) {
	if err := m.d.parseObjectColon(); err != nil {
		return nil, err
	}
	return m.d, nil
}

// ---- numbers ----------------------------------------------------------------------------

// pow10 is serde_json's POW10: 1e0 to 1e308 as Rust's literals give them.
var pow10 = func() (t [309]float64) {
	for i := range t {
		t[i], _ = strconv.ParseFloat("1e"+strconv.Itoa(i), 64)
	}
	return t
}()

// overflows is serde_json's overflow!(a * 10 + b, max).
func overflows[T uint64 | int32](a, b, max T) bool {
	return a >= max/10 && (a > max/10 || b > max%10)
}

func floatNumber(f float64) Number { return Number{kind: numFloat, f: f} }

func (d *jsonDecoder) parseInteger(positive bool) (Number, error) {
	next, ok := d.next()
	if !ok {
		return Number{}, d.error(codeEofValue)
	}
	switch {
	case next == '0':
		if c := d.peekOrNull(); c >= '0' && c <= '9' {
			return Number{}, d.peekError(codeInvalidNumber)
		}
		return d.parseNumber(positive, 0)
	case next >= '1' && next <= '9':
		significand := uint64(next - '0')
		for {
			c := d.peekOrNull()
			if c < '0' || c > '9' {
				return d.parseNumber(positive, significand)
			}
			digit := uint64(c - '0')
			if overflows(significand, digit, math.MaxUint64) {
				f, err := d.parseLongInteger(positive, significand)
				return floatNumber(f), err
			}
			d.eat()
			significand = significand*10 + digit
		}
	}
	return Number{}, d.error(codeInvalidNumber)
}

func (d *jsonDecoder) parseNumber(positive bool, significand uint64) (Number, error) {
	switch d.peekOrNull() {
	case '.':
		f, err := d.parseDecimal(positive, significand, 0)
		return floatNumber(f), err
	case 'e', 'E':
		f, err := d.parseExponent(positive, significand, 0)
		return floatNumber(f), err
	}
	if positive {
		return Number{kind: numPosInt, u: significand}, nil
	}
	neg := -int64(significand) // wraps as Rust's wrapping_neg does
	if neg >= 0 {
		// An underflow, or -0.
		return floatNumber(-float64(significand)), nil
	}
	return Number{kind: numNegInt, i: neg}, nil
}

func (d *jsonDecoder) parseDecimal(positive bool, significand uint64, exponentBefore int32) (float64, error) {
	d.eat()
	var exponentAfter int32
	for {
		c := d.peekOrNull()
		if c < '0' || c > '9' {
			break
		}
		digit := uint64(c - '0')
		if overflows(significand, digit, math.MaxUint64) {
			return d.parseDecimalOverflow(positive, significand, exponentBefore+exponentAfter)
		}
		d.eat()
		significand = significand*10 + digit
		exponentAfter--
	}
	if exponentAfter == 0 {
		if _, ok := d.peek(); ok {
			return 0, d.peekError(codeInvalidNumber)
		}
		return 0, d.peekError(codeEofValue)
	}
	exponent := exponentBefore + exponentAfter
	if c := d.peekOrNull(); c == 'e' || c == 'E' {
		return d.parseExponent(positive, significand, exponent)
	}
	return d.f64FromParts(positive, significand, exponent)
}

func (d *jsonDecoder) parseExponent(positive bool, significand uint64, startingExp int32) (float64, error) {
	d.eat()
	positiveExp := true
	switch d.peekOrNull() {
	case '+':
		d.eat()
	case '-':
		d.eat()
		positiveExp = false
	}
	next, ok := d.next()
	if !ok {
		return 0, d.error(codeEofValue)
	}
	if next < '0' || next > '9' {
		return 0, d.error(codeInvalidNumber)
	}
	exp := int32(next - '0')
	for {
		c := d.peekOrNull()
		if c < '0' || c > '9' {
			break
		}
		d.eat()
		digit := int32(c - '0')
		if overflows(exp, digit, math.MaxInt32) {
			return d.parseExponentOverflow(positive, significand == 0, positiveExp)
		}
		exp = exp*10 + digit
	}
	var final int32
	if positiveExp {
		final = saturating(int64(startingExp) + int64(exp))
	} else {
		final = saturating(int64(startingExp) - int64(exp))
	}
	return d.f64FromParts(positive, significand, final)
}

func saturating(x int64) int32 {
	return int32(max(math.MinInt32, min(math.MaxInt32, x)))
}

// parseDecimalOverflow drops the digits a u64 cannot hold.
func (d *jsonDecoder) parseDecimalOverflow(positive bool, significand uint64, exponent int32) (float64, error) {
	for c := d.peekOrNull(); c >= '0' && c <= '9'; c = d.peekOrNull() {
		d.eat()
	}
	if c := d.peekOrNull(); c == 'e' || c == 'E' {
		return d.parseExponent(positive, significand, exponent)
	}
	return d.f64FromParts(positive, significand, exponent)
}

func (d *jsonDecoder) parseExponentOverflow(positive, zeroSignificand, positiveExp bool) (float64, error) {
	if !zeroSignificand && positiveExp {
		return 0, d.error(codeNumberOutOfRange)
	}
	for c := d.peekOrNull(); c >= '0' && c <= '9'; c = d.peekOrNull() {
		d.eat()
	}
	if positive {
		return 0, nil
	}
	return math.Copysign(0, -1), nil
}

func (d *jsonDecoder) parseLongInteger(positive bool, significand uint64) (float64, error) {
	var exponent int32
	for {
		switch c := d.peekOrNull(); {
		case c >= '0' && c <= '9':
			d.eat()
			exponent++
		case c == '.':
			return d.parseDecimal(positive, significand, exponent)
		case c == 'e' || c == 'E':
			return d.parseExponent(positive, significand, exponent)
		default:
			return d.f64FromParts(positive, significand, exponent)
		}
	}
}

// f64FromParts is serde_json's f64_from_parts without the float_roundtrip feature: the
// significand times or over a power of ten, which is not always the closest float to the text.
func (d *jsonDecoder) f64FromParts(positive bool, significand uint64, exponent int32) (float64, error) {
	f := float64(significand)
	for {
		abs := int64(exponent)
		if abs < 0 {
			abs = -abs
		}
		if abs < int64(len(pow10)) {
			if exponent >= 0 {
				f *= pow10[abs]
				if math.IsInf(f, 0) {
					return 0, d.error(codeNumberOutOfRange)
				}
			} else {
				f /= pow10[abs]
			}
			break
		}
		if f == 0 {
			break
		}
		if exponent >= 0 {
			return 0, d.error(codeNumberOutOfRange)
		}
		f /= 1e308
		exponent += 308
	}
	if positive {
		return f, nil
	}
	return -f, nil
}

// ---- strings ----------------------------------------------------------------------------

// skipToEscape moves to the next ", \ or control character.
func (d *jsonDecoder) skipToEscape() {
	for d.index < len(d.data) {
		c := d.data[d.index]
		if c == '"' || c == '\\' || c < 0x20 {
			return
		}
		d.index++
	}
}

// parseStr reads a string whose opening quote is eaten: SliceRead::parse_str.
func (d *jsonDecoder) parseStr() (string, error) {
	start := d.index
	var scratch []byte
	for {
		d.skipToEscape()
		if d.index == len(d.data) {
			return "", d.error(codeEofString)
		}
		switch d.data[d.index] {
		case '"':
			var raw []byte
			if len(scratch) == 0 {
				raw = d.data[start:d.index]
			} else {
				raw = append(scratch, d.data[start:d.index]...)
			}
			d.index++
			return d.asStr(raw)
		case '\\':
			scratch = append(scratch, d.data[start:d.index]...)
			d.index++
			var err error
			if scratch, err = d.parseEscape(scratch); err != nil {
				return "", err
			}
			start = d.index
		default:
			d.index++
			return "", d.error(codeControlChar)
		}
	}
}

// asStr checks the UTF-8 of a string's bytes, pointing at the first bad byte as serde_json does
// (approximately, when the string held escapes).
func (d *jsonDecoder) asStr(raw []byte) (string, error) {
	valid := validUpTo(raw)
	if valid == len(raw) {
		return string(raw), nil
	}
	line, col := d.positionOf(d.index)
	col = max(0, col-(len(raw)-valid))
	return "", &DecodeError{Message: codeInvalidUnicode, Line: line, Column: col, Syntax: true}
}

// validUpTo is Rust's Utf8Error::valid_up_to: the length of the longest valid prefix.
func validUpTo(b []byte) int {
	i := 0
	for i < len(b) {
		if b[i] < utf8.RuneSelf {
			i++
			continue
		}
		r, size := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && size <= 1 {
			return i
		}
		i += size
	}
	return i
}

func (d *jsonDecoder) parseEscape(scratch []byte) ([]byte, error) {
	ch, ok := d.next()
	if !ok {
		return scratch, d.error(codeEofString)
	}
	switch ch {
	case '"', '\\', '/':
		return append(scratch, ch), nil
	case 'b':
		return append(scratch, '\b'), nil
	case 'f':
		return append(scratch, '\f'), nil
	case 'n':
		return append(scratch, '\n'), nil
	case 'r':
		return append(scratch, '\r'), nil
	case 't':
		return append(scratch, '\t'), nil
	case 'u':
		return d.parseUnicodeEscape(scratch)
	}
	return scratch, d.error(codeInvalidEscape)
}

func (d *jsonDecoder) parseUnicodeEscape(scratch []byte) ([]byte, error) {
	n, err := d.decodeHexEscape()
	if err != nil {
		return scratch, err
	}
	if n >= 0xDC00 && n <= 0xDFFF {
		// serde_json's name for a trailing surrogate on its own.
		return scratch, d.error(codeLoneSurrogate)
	}
	if n < 0xD800 || n > 0xDBFF {
		return utf8.AppendRune(scratch, rune(n)), nil
	}
	for _, want := range []byte{'\\', 'u'} {
		c, ok := d.peek()
		if !ok {
			return scratch, d.error(codeEofString)
		}
		d.eat()
		if c != want {
			return scratch, d.error(codeUnexpectedEndHex)
		}
	}
	n2, err := d.decodeHexEscape()
	if err != nil {
		return scratch, err
	}
	if n2 < 0xDC00 || n2 > 0xDFFF {
		return scratch, d.error(codeLoneSurrogate)
	}
	r := (rune(n)-0xD800)<<10 | (rune(n2) - 0xDC00) + 0x10000
	return utf8.AppendRune(scratch, r), nil
}

func (d *jsonDecoder) decodeHexEscape() (uint16, error) {
	if len(d.data)-d.index < 4 {
		d.index = len(d.data)
		return 0, d.error(codeEofString)
	}
	var n uint16
	valid := true
	for _, c := range d.data[d.index : d.index+4] {
		v, ok := hexValue(c)
		valid = valid && ok
		n = n<<4 | uint16(v)
	}
	d.index += 4
	if !valid {
		return 0, d.error(codeInvalidEscape)
	}
	return n, nil
}

func hexValue(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// ---- skipping a value -------------------------------------------------------------------

// ignoreStr is SliceRead::ignore_str: it checks escapes for shape only.
func (d *jsonDecoder) ignoreStr() error {
	for {
		d.skipToEscape()
		if d.index == len(d.data) {
			return d.error(codeEofString)
		}
		switch d.data[d.index] {
		case '"':
			d.index++
			return nil
		case '\\':
			d.index++
			ch, ok := d.next()
			if !ok {
				return d.error(codeEofString)
			}
			switch ch {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				if _, err := d.decodeHexEscape(); err != nil {
					return err
				}
			default:
				return d.error(codeInvalidEscape)
			}
		default:
			return d.error(codeControlChar)
		}
	}
}

// ignoreValue is Deserializer::ignore_value, which skips a value of any depth with a stack of
// its own and so knows no recursion limit.
func (d *jsonDecoder) ignoreValue() error {
	var stack []byte
	var enclosing byte // 0: none
	for {
		peek, ok := d.parseWhitespace()
		if !ok {
			return d.peekError(codeEofValue)
		}
		var frame byte
		switch {
		case peek == 'n':
			d.eat()
			if err := d.parseIdent("ull"); err != nil {
				return err
			}
		case peek == 't':
			d.eat()
			if err := d.parseIdent("rue"); err != nil {
				return err
			}
		case peek == 'f':
			d.eat()
			if err := d.parseIdent("alse"); err != nil {
				return err
			}
		case peek == '-':
			d.eat()
			if err := d.ignoreInteger(); err != nil {
				return err
			}
		case peek >= '0' && peek <= '9':
			if err := d.ignoreInteger(); err != nil {
				return err
			}
		case peek == '"':
			d.eat()
			if err := d.ignoreStr(); err != nil {
				return err
			}
		case peek == '[' || peek == '{':
			if enclosing != 0 {
				stack = append(stack, enclosing)
				enclosing = 0
			}
			d.eat()
			frame = peek
		default:
			return d.peekError(codeExpectedValue)
		}

		acceptComma := false
		if frame == 0 {
			if enclosing == 0 {
				return nil
			}
			frame, enclosing, acceptComma = enclosing, 0, true
		}

		for {
			b, ok := d.parseWhitespace()
			closes := ok && (b == ']' && frame == '[' || b == '}' && frame == '{')
			if ok && b == ',' && acceptComma {
				d.eat()
				break
			}
			if !ok {
				if frame == '[' {
					return d.peekError(codeEofList)
				}
				return d.peekError(codeEofObject)
			}
			if !closes {
				if acceptComma {
					if frame == '[' {
						return d.peekError(codeExpectedListEnd)
					}
					return d.peekError(codeExpectedObjEnd)
				}
				break
			}
			d.eat()
			if len(stack) == 0 {
				return nil
			}
			frame = stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			acceptComma = true
		}

		if frame == '{' {
			b, ok := d.parseWhitespace()
			switch {
			case !ok:
				return d.peekError(codeEofObject)
			case b != '"':
				return d.peekError(codeKeyMustBeString)
			}
			d.eat()
			if err := d.ignoreStr(); err != nil {
				return err
			}
			b, ok = d.parseWhitespace()
			switch {
			case !ok:
				return d.peekError(codeEofObject)
			case b != ':':
				return d.peekError(codeExpectedColon)
			}
			d.eat()
		}
		enclosing = frame
	}
}

func (d *jsonDecoder) ignoreInteger() error {
	switch c := d.nextOrNull(); {
	case c == '0':
		if c := d.peekOrNull(); c >= '0' && c <= '9' {
			return d.peekError(codeInvalidNumber)
		}
	case c >= '1' && c <= '9':
		for c := d.peekOrNull(); c >= '0' && c <= '9'; c = d.peekOrNull() {
			d.eat()
		}
	default:
		return d.error(codeInvalidNumber)
	}
	switch d.peekOrNull() {
	case '.':
		return d.ignoreDecimal()
	case 'e', 'E':
		return d.ignoreExponent()
	}
	return nil
}

func (d *jsonDecoder) ignoreDecimal() error {
	d.eat()
	digits := false
	for c := d.peekOrNull(); c >= '0' && c <= '9'; c = d.peekOrNull() {
		d.eat()
		digits = true
	}
	if !digits {
		return d.peekError(codeInvalidNumber)
	}
	if c := d.peekOrNull(); c == 'e' || c == 'E' {
		return d.ignoreExponent()
	}
	return nil
}

func (d *jsonDecoder) ignoreExponent() error {
	d.eat()
	if c := d.peekOrNull(); c == '+' || c == '-' {
		d.eat()
	}
	if c := d.nextOrNull(); c < '0' || c > '9' {
		return d.error(codeInvalidNumber)
	}
	for c := d.peekOrNull(); c >= '0' && c <= '9'; c = d.peekOrNull() {
		d.eat()
	}
	return nil
}
