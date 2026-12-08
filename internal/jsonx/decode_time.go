package jsonx

import (
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// chrono's ParseError texts.
var (
	errTimeOutOfRange = errors.New("input is out of range")
	errTimeImpossible = errors.New("no possible date and time matching input")
	errTimeNotEnough  = errors.New("input is not enough for unique date and time")
	errTimeInvalid    = errors.New("input contains invalid characters")
	errTimeTooShort   = errors.New("premature end of input")
	errTimeTooLong    = errors.New("trailing input")
)

// ParseTime reads s as chrono's DateTime<Utc>::from_str does, which is how serde reads a
// DateTime<Utc>: a relaxed RFC 3339 (parse_rfc3339_relaxed). Whitespace may lead and trail and
// may stand around the separators, the date and time separator may be T, t or a space, a field
// may have fewer digits than RFC 3339 asks, a year may carry a sign and more digits, the seconds
// fraction may be long (digits past the ninth are dropped), and the offset is Z, z, UTC (any
// case) or ±hh[:]mm, with U+2212 also taken as the minus sign. A failure has chrono's text, such
// as "input contains invalid characters" or "premature end of input". A leap second (:60) comes
// out as the first instant of the next second, as time.Time holds no leap seconds.
func ParseTime(s string) (time.Time, error) {
	var p parsedTime
	rest, err := p.rfc3339Relaxed(s)
	if err != nil {
		return time.Time{}, err
	}
	if strings.TrimLeftFunc(rest, unicode.IsSpace) != "" {
		return time.Time{}, errTimeTooLong
	}
	return p.toTime()
}

// parsedTime is the part of chrono's Parsed that parse_rfc3339_relaxed fills.
type parsedTime struct {
	year, month, day           int64
	hour, minute, second, nano int64
	offset                     int64
	hasNano                    bool
}

// The range of years chrono's NaiveDate holds.
const (
	chronoMinYear = -262143
	chronoMaxYear = 262142
)

func (p *parsedTime) rfc3339Relaxed(s string) (string, error) {
	var err error
	// Date: year, -, month, -, day; a Numeric item and a Space item both skip whitespace.
	if s, err = numericItem(s, 4, true, func(v int64) error {
		if v < -1<<31 || v > 1<<31-1 {
			return errTimeOutOfRange
		}
		p.year = v
		return nil
	}); err != nil {
		return "", err
	}
	for _, step := range []struct {
		lit string
		set func(int64) error
	}{
		{"-", rangeSetter(&p.month, 1, 12)},
		{"-", rangeSetter(&p.day, 1, 31)},
	} {
		if s, err = literalItem(trimSpace(s), step.lit); err != nil {
			return "", err
		}
		if s, err = numericItem(s, 2, false, step.set); err != nil {
			return "", err
		}
	}

	switch {
	case s == "":
		return "", errTimeTooShort
	case s[0] == 't' || s[0] == 'T' || s[0] == ' ':
		s = s[1:]
	default:
		return "", errTimeInvalid
	}

	// Time: hour, :, minute, :, second, an optional fraction, then whitespace.
	if s, err = numericItem(s, 2, false, rangeSetter(&p.hour, 0, 23)); err != nil {
		return "", err
	}
	for _, set := range []func(int64) error{rangeSetter(&p.minute, 0, 59), rangeSetter(&p.second, 0, 60)} {
		if s, err = literalItem(trimSpace(s), ":"); err != nil {
			return "", err
		}
		if s, err = numericItem(s, 2, false, set); err != nil {
			return "", err
		}
	}
	if strings.HasPrefix(s, ".") {
		if s, err = p.nanosecond(s[1:]); err != nil {
			return "", err
		}
	}
	s = trimSpace(s)

	// Offset.
	s = trimSpace(s)
	if len(s) >= 3 && strings.EqualFold(s[:3], "UTC") {
		return s[3:], nil
	}
	rest, offset, err := timezoneOffset(s)
	if err != nil {
		return "", err
	}
	p.offset = offset
	return rest, nil
}

func trimSpace(s string) string { return strings.TrimLeftFunc(s, unicode.IsSpace) }

func rangeSetter(field *int64, lo, hi int64) func(int64) error {
	return func(v int64) error {
		if v < lo || v > hi {
			return errTimeOutOfRange
		}
		*field = v
		return nil
	}
}

// literalItem is chrono's Item::Literal.
func literalItem(s, lit string) (string, error) {
	if len(s) < len(lit) {
		return "", errTimeTooShort
	}
	if !strings.HasPrefix(s, lit) {
		return "", errTimeInvalid
	}
	return s[len(lit):], nil
}

// numericItem is chrono's Item::Numeric: leading whitespace, then at least one and at most width
// digits; a signed field with an explicit sign takes any number of digits.
func numericItem(s string, width int, signed bool, set func(int64) error) (string, error) {
	s = trimSpace(s)
	var v int64
	var err error
	switch {
	case signed && strings.HasPrefix(s, "-"):
		if s, v, err = scanNumber(s[1:], 1, -1); err != nil {
			return "", err
		}
		v = -v
	case signed && strings.HasPrefix(s, "+"):
		if s, v, err = scanNumber(s[1:], 1, -1); err != nil {
			return "", err
		}
	default:
		if s, v, err = scanNumber(s, 1, width); err != nil {
			return "", err
		}
	}
	return s, set(v)
}

// scanNumber is chrono's scan::number; max < 0 is no limit.
func scanNumber(s string, minDigits, maxDigits int) (string, int64, error) {
	if len(s) < minDigits {
		return "", 0, errTimeTooShort
	}
	var n int64
	i := 0
	for ; i < len(s) && (maxDigits < 0 || i < maxDigits); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			if i < minDigits {
				return "", 0, errTimeInvalid
			}
			return s[i:], n, nil
		}
		if n > (1<<63-1-int64(c-'0'))/10 {
			return "", 0, errTimeOutOfRange
		}
		n = n*10 + int64(c-'0')
	}
	return s[i:], n, nil
}

// nanosecond is chrono's scan::nanosecond: one to nine digits, scaled, and any digits after
// them skipped.
func (p *parsedTime) nanosecond(s string) (string, error) {
	rest, v, err := scanNumber(s, 1, 9)
	if err != nil {
		return "", err
	}
	scale := [10]int64{0, 100_000_000, 10_000_000, 1_000_000, 100_000, 10_000, 1_000, 100, 10, 1}
	p.nano = v * scale[len(s)-len(rest)]
	p.hasNano = true
	return strings.TrimLeft(rest, "0123456789"), nil
}

// timezoneOffset is chrono's scan::timezone_offset with colon_or_space, Z allowed, minutes
// required and U+2212 taken as a minus sign.
func timezoneOffset(s string) (string, int64, error) {
	if s != "" && (s[0] == 'Z' || s[0] == 'z') {
		return s[1:], 0, nil
	}
	negative := false
	r, size := utf8.DecodeRuneInString(s)
	switch {
	case s == "":
		return "", 0, errTimeTooShort
	case r == '+':
	case r == '-', r == '−':
		negative = true
	default:
		return "", 0, errTimeInvalid
	}
	s = s[size:]
	if len(s) < 2 {
		return "", 0, errTimeTooShort
	}
	if !isDigit(s[0]) || !isDigit(s[1]) {
		return "", 0, errTimeInvalid
	}
	hours := int64(s[0]-'0')*10 + int64(s[1]-'0')
	s = strings.TrimLeftFunc(s[2:], func(r rune) bool { return r == ':' || unicode.IsSpace(r) })
	if len(s) < 2 {
		return "", 0, errTimeTooShort
	}
	var minutes int64
	switch {
	case s[0] >= '0' && s[0] <= '5' && isDigit(s[1]):
		minutes = int64(s[0]-'0')*10 + int64(s[1]-'0')
	case s[0] >= '6' && s[0] <= '9' && isDigit(s[1]):
		return "", 0, errTimeOutOfRange
	default:
		return "", 0, errTimeInvalid
	}
	seconds := hours*3600 + minutes*60
	if negative {
		seconds = -seconds
	}
	return s[2:], seconds, nil
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// toTime is Parsed::to_datetime for what rfc3339Relaxed sets.
func (p *parsedTime) toTime() (time.Time, error) {
	if p.year < chronoMinYear || p.year > chronoMaxYear {
		return time.Time{}, errTimeOutOfRange
	}
	date := time.Date(int(p.year), time.Month(p.month), int(p.day), 0, 0, 0, 0, time.UTC)
	if date.Day() != int(p.day) {
		return time.Time{}, errTimeOutOfRange // no such day in that month
	}
	second, nano := p.second, int64(0)
	if second == 60 {
		second, nano = 59, 1_000_000_000
	}
	if p.hasNano {
		nano += p.nano
	}
	if p.offset <= -86_400 || p.offset >= 86_400 {
		return time.Time{}, errTimeOutOfRange
	}
	local := date.Add(time.Duration(p.hour)*time.Hour + time.Duration(p.minute)*time.Minute +
		time.Duration(second)*time.Second + time.Duration(nano))
	utc := local.Add(-time.Duration(p.offset) * time.Second)
	if y := utc.Year(); y < chronoMinYear || y > chronoMaxYear {
		return time.Time{}, errTimeImpossible
	}
	return utc, nil
}
