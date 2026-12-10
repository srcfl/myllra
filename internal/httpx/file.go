package httpx

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
)

// FileCSP is the Content-Security-Policy of a file the server gives out: nothing in it may load,
// run or be framed, should a browser render it after all.
const FileCSP = "default-src 'none'; sandbox; frame-ancestors 'none'"

// ReadUpload reads the whole body of an upload, which may be up to most bytes: it reads one byte
// more, if there is one, so that the caller can tell a file that is too large. The body must be
// limited to at least most+1 bytes, not to MaxBodyBytes.
func ReadUpload(r *http.Request, most int64) ([]byte, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return []byte{}, nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, most+1))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			return body, nil
		}
		return nil, apierr.Invalid(unreadableBody)
	}
	return body, nil
}

// WriteFile sends a file as a download, never as a page: Content-Disposition attachment with its
// name, the content type the server decided on, nosniff, and a policy that lets nothing in it
// load or run. Its SHA-256 goes in api.FileSHA256Header so that a client can check what came.
func WriteFile(w http.ResponseWriter, name, contentType, sha256 string, body []byte) {
	h := w.Header()
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	if disposition == "" {
		disposition = "attachment"
	}
	h.Set("Content-Type", contentType)
	h.Set("Content-Disposition", disposition)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", FileCSP)
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")
	h.Set(api.FileSHA256Header, sha256)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
