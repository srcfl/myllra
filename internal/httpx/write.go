package httpx

import (
	"net/http"
	"strconv"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/jsonx"
)

// MaxBodyBytes is the largest body the server reads (axum's DefaultBodyLimit in the Rust build).
const MaxBodyBytes = 64 * 1024

// WriteJSON writes v as axum::Json did: Content-Type application/json and the jsonx bytes.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	body, err := jsonx.Marshal(v)
	if err != nil {
		WriteError(w, apierr.Internal())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// WriteError writes a failure: its status, the JSON body and, with rate_limited, Retry-After.
func WriteError(w http.ResponseWriter, err *apierr.Error) {
	if err.RetryAfter != nil {
		w.Header().Set("Retry-After", strconv.FormatUint(*err.RetryAfter, 10))
	}
	WriteJSON(w, err.Status, err.Body())
}

// HandlerFunc is a handler that may fail. Serve writes the failure with WriteError after
// apierr.Classify; a handler that already wrote a response returns nil.
type HandlerFunc func(w http.ResponseWriter, r *http.Request) error
