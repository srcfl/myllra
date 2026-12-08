package httpx

import (
	"net/http/httptest"
	"testing"

	"github.com/srcfl/myllra/internal/apierr"
)

func TestWriteErrorBytes(t *testing.T) {
	w := httptest.NewRecorder()
	WriteError(w, apierr.RateLimited(7))
	if w.Code != 429 || w.Header().Get("Retry-After") != "7" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatal(w.Code, w.Header())
	}
	want := `{"error":{"code":"rate_limited","message":"Too many posts in the last minute; try again in 7 seconds."}}`
	if w.Body.String() != want {
		t.Fatalf("got  %s\nwant %s", w.Body.String(), want)
	}
}
