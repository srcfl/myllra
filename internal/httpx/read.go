package httpx

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/jsonx"
)

// The texts of extract.rs.
const (
	unreadableBody = "The body could not be read; send it again."
	wrongPathType  = "A value in the path has the wrong type; check the id."
)

// ReadBody reads the whole body: 413 too_large past MaxBodyBytes, 400 invalid "The body could
// not be read; send it again." when it cannot be read. A body of exactly MaxBodyBytes is read.
// The body may already be wrapped in http.MaxBytesReader; that limit counts as too large too.
func ReadBody(r *http.Request) ([]byte, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return []byte{}, nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBodyBytes+1))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			return nil, apierr.TooLarge()
		}
		return nil, apierr.Invalid(unreadableBody)
	}
	if len(body) > MaxBodyBytes {
		return nil, apierr.TooLarge()
	}
	return body, nil
}

// ReadJSON reads a JSON body into v by serde's rules (jsonx.DecodeStrict). A body that does not
// fit is 400 invalid "The body is not the JSON this route takes (<serde text>); fix it and send
// again." The content type is not checked, so curl -d works as it is.
func ReadJSON(r *http.Request, v any) error {
	body, err := ReadBody(r)
	if err != nil {
		return err
	}
	return decodeBody(body, v)
}

// ReadOptionalJSON is ReadJSON where a body of only ASCII whitespace, or none, is the same as {}:
// v is set to its zero value, which is what Rust's Default gives the request types that take an
// optional body. Defaulter is not called, as Default does not use serde's defaults.
func ReadOptionalJSON(r *http.Request, v any) error {
	body, err := ReadBody(r)
	if err != nil {
		return err
	}
	if isASCIIWhitespace(body) {
		return zero(v)
	}
	return decodeBody(body, v)
}

func decodeBody(body []byte, v any) error {
	err := jsonx.DecodeStrict(body, v, jsonx.DecodeOptions{})
	if de, ok := errors.AsType[*jsonx.DecodeError](err); ok {
		return apierr.Invalid("The body is not the JSON this route takes (" + de.Error() +
			"); fix it and send again.")
	}
	return err
}

// isASCIIWhitespace is Rust's u8::is_ascii_whitespace for every byte: space, tab, line feed,
// form feed and carriage return; not the vertical tab.
func isASCIIWhitespace(b []byte) bool {
	for _, c := range b {
		switch c {
		case ' ', '\t', '\n', '\f', '\r':
		default:
			return false
		}
	}
	return true
}

// ReadQuery reads the query string into v as serde_urlencoded does (jsonx.DecodeQuery): 400
// invalid "The query string does not fit this route (Failed to deserialize query string:
// <text>); fix it and send again.", with axum's words in front of serde's.
func ReadQuery(r *http.Request, v any) error {
	err := jsonx.DecodeQuery(r.URL.RawQuery, v)
	if de, ok := errors.AsType[*jsonx.DecodeError](err); ok {
		return apierr.Invalid("The query string does not fit this route (Failed to deserialize " +
			"query string: " + de.Error() + "); fix it and send again.")
	}
	return err
}

// PathInt64 reads a path value as an i64, as axum's Path<i64> does: PathString, then Rust's i64
// FromStr (an optional sign, then digits). Anything else is 400 invalid "A value in the path has
// the wrong type; check the id." So /messages/%2531 is 400, as the value is %31, not 1.
func PathInt64(r *http.Request, name string) (int64, error) {
	text, err := PathString(r, name)
	if err != nil {
		return 0, err
	}
	n, err := jsonx.ParseRustInt(text, 64)
	if err != nil {
		return 0, apierr.Invalid(wrongPathType)
	}
	return n, nil
}

// PathString reads a path value as axum's Path<String> does. The router has already
// percent-decoded the segment, once, as axum did; decoding it again here would read %2531 as 1.
// A value whose bytes are not UTF-8 is 400 invalid "A value in the path has the wrong type;
// check the id." Every handler reads its path values through here.
func PathString(r *http.Request, name string) (string, error) {
	value := r.PathValue(name)
	if !utf8.ValidString(value) {
		return "", apierr.Invalid(wrongPathType)
	}
	return value, nil
}

func zero(v any) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("httpx: ReadOptionalJSON needs a non-nil pointer, not %T", v)
	}
	rv.Elem().SetZero()
	return nil
}
