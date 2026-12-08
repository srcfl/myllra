package httpx

import "net/http"

// ReadBody reads the whole body: 413 too_large past MaxBodyBytes, 400 invalid "The body could
// not be read; send it again." when it cannot be read.
func ReadBody(r *http.Request) ([]byte, error) { panic("not ported: wire") }

// ReadJSON reads a JSON body into v by serde's rules (jsonx.DecodeStrict). A body that does not
// fit is 400 invalid "The body is not the JSON this route takes (<serde text>); fix it and send
// again." The content type is not checked, so curl -d works as it is.
func ReadJSON(r *http.Request, v any) error { panic("not ported: wire") }

// ReadOptionalJSON is ReadJSON where a body of only ASCII whitespace is the same as {}.
func ReadOptionalJSON(r *http.Request, v any) error { panic("not ported: wire") }

// ReadQuery reads the query string into v as serde_urlencoded does: 400 invalid "The query
// string does not fit this route (<text>); fix it and send again."
func ReadQuery(r *http.Request, v any) error { panic("not ported: wire") }

// PathInt64 reads a path value as an i64: 400 invalid "A value in the path has the wrong type;
// check the id." when it is not one.
func PathInt64(r *http.Request, name string) (int64, error) { panic("not ported: wire") }
