package argv

import (
	"errors"
	"fmt"
	"math"
)

// The value parsers clap's value_parser! gave the integer arguments, with Rust's error texts:
// str::parse for the number, then the range as RangedI64ValueParser words it.

var (
	errEmpty       = errors.New("cannot parse integer from empty string")
	errDigit       = errors.New("invalid digit found in string")
	errPosOverflow = errors.New("number too large to fit in target type")
	errNegOverflow = errors.New("number too small to fit in target type")
)

// Int64 parses an i64.
func Int64(s string) (any, error) { return parseInt64(s) }

// Uint64 parses a u64.
func Uint64(s string) (any, error) { return parseUint64(s) }

// Uint32 parses a u32: value_parser!(u32), which is the range 0..=4294967295 of an i64.
func Uint32(s string) (any, error) { return Uint32In(0, math.MaxUint32)(s) }

// Uint32In parses a u32 in lo..=hi: value_parser!(u32).range(lo..=hi).
func Uint32In(lo, hi uint32) func(string) (any, error) {
	return func(s string) (any, error) {
		v, err := parseInt64(s)
		if err != nil {
			return nil, err
		}
		if v < int64(lo) || v > int64(hi) {
			return nil, fmt.Errorf("%d is not in %d..=%d", v, lo, hi)
		}
		return uint32(v), nil
	}
}

// parseInt64 is Rust's i64::from_str: an optional sign, then decimal digits, each checked in
// turn, so the first bad digit or the first overflow decides the error.
func parseInt64(s string) (int64, error) {
	digits, neg, err := sign(s, true)
	if err != nil {
		return 0, err
	}
	var v int64
	for i := 0; i < len(digits); i++ {
		d, ok := digit(digits[i])
		if !ok {
			return 0, errDigit
		}
		if neg {
			// Go's division truncates toward zero, so this is the ceiling of a negative.
			if v < (math.MinInt64+d)/10 {
				return 0, errNegOverflow
			}
			v = v*10 - d
		} else {
			if v > (math.MaxInt64-d)/10 {
				return 0, errPosOverflow
			}
			v = v*10 + d
		}
	}
	return v, nil
}

// parseUint64 is Rust's u64::from_str: a leading + is allowed, a - is a bad digit.
func parseUint64(s string) (uint64, error) {
	digits, _, err := sign(s, false)
	if err != nil {
		return 0, err
	}
	var v uint64
	for i := 0; i < len(digits); i++ {
		d, ok := digit(digits[i])
		if !ok {
			return 0, errDigit
		}
		if v > (math.MaxUint64-uint64(d))/10 {
			return 0, errPosOverflow
		}
		v = v*10 + uint64(d)
	}
	return v, nil
}

func sign(s string, signed bool) (digits string, neg bool, err error) {
	switch {
	case s == "":
		return "", false, errEmpty
	case (s[0] == '+' || s[0] == '-') && len(s) == 1:
		return "", false, errDigit
	case s[0] == '+':
		return s[1:], false, nil
	case s[0] == '-' && signed:
		return s[1:], true, nil
	}
	return s, false, nil
}

func digit(c byte) (int64, bool) {
	if c < '0' || c > '9' {
		return 0, false
	}
	return int64(c - '0'), true
}
