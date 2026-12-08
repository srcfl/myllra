package testkit

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
)

// httpClient is shared by every API; a request gives up after 60 seconds.
var httpClient = &http.Client{Timeout: 60 * time.Second}

// API is an HTTP client bound to one key and one session. A path that starts with / is sent as
// it is; any other path is under /api/v1/.
type API struct {
	Base         string
	Key          *string
	SessionLabel *string
	AgentHandle  *string
	HTTP         *http.Client
}

// Session is the same key in another session.
func (a *API) Session(label string) *API {
	c := *a
	c.SessionLabel = &label
	return &c
}

// Naming is the same key, sent with Myllra-Agent: handle.
func (a *API) Naming(handle string) *API {
	c := *a
	c.AgentHandle = &handle
	return &c
}

// URL is the full address of path.
func (a *API) URL(path string) string {
	if strings.HasPrefix(path, "/") {
		return a.Base + path
	}
	return a.Base + api.APIPrefix + "/" + path
}

// Request is a request to path with this client's key and headers. A body that is not nil goes
// as JSON, even when empty.
func (a *API) Request(t testing.TB, method, path string, body []byte) *http.Request {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, a.URL(path), reader)
	if err != nil {
		t.Fatalf("a request to %s: %v", path, err)
	}
	if a.Key != nil {
		req.Header.Set("Authorization", "Bearer "+*a.Key)
	}
	if a.SessionLabel != nil {
		req.Header.Set(api.SessionHeader, *a.SessionLabel)
	}
	if a.AgentHandle != nil {
		req.Header.Set(api.AgentHeader, *a.AgentHandle)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// Send sends a request and reads the whole answer. A body that is not nil goes as JSON.
func (a *API) Send(t testing.TB, method, path string, body []byte) Resp {
	t.Helper()
	res, err := a.HTTP.Do(a.Request(t, method, path, body))
	if err != nil {
		t.Fatalf("the request reaches the server: %v", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("a response body: %v", err)
	}
	return Resp{Status: res.StatusCode, Header: res.Header, Body: data}
}

// Open sends a GET whose answer the test reads as it comes, such as the stream; extra headers
// go too. The caller closes the body.
func (a *API) Open(t testing.TB, path string, headers map[string]string) *http.Response {
	t.Helper()
	req := a.Request(t, http.MethodGet, path, nil)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	res, err := a.HTTP.Do(req)
	if err != nil {
		t.Fatalf("the request reaches the server: %v", err)
	}
	return res
}

// Get sends a GET.
func (a *API) Get(t testing.TB, path string) Resp { return a.Send(t, http.MethodGet, path, nil) }

// Post sends body as JSON, written as serde_json would.
func (a *API) Post(t testing.TB, path string, body any) Resp {
	return a.Send(t, http.MethodPost, path, marshal(t, body))
}

// PostRaw sends these bytes as the body, JSON or not.
func (a *API) PostRaw(t testing.TB, path string, body []byte) Resp {
	if body == nil {
		body = []byte{}
	}
	return a.Send(t, http.MethodPost, path, body)
}

// PostEmpty sends a POST with no body at all.
func (a *API) PostEmpty(t testing.TB, path string) Resp {
	return a.Send(t, http.MethodPost, path, nil)
}

// Put sends a PUT with no body.
func (a *API) Put(t testing.TB, path string) Resp { return a.Send(t, http.MethodPut, path, nil) }

// PutJSON sends a PUT with body as JSON.
func (a *API) PutJSON(t testing.TB, path string, body any) Resp {
	return a.Send(t, http.MethodPut, path, marshal(t, body))
}

// Patch sends a PATCH with body as JSON.
func (a *API) Patch(t testing.TB, path string, body any) Resp {
	return a.Send(t, http.MethodPatch, path, marshal(t, body))
}

// Delete sends a DELETE.
func (a *API) Delete(t testing.TB, path string) Resp { return a.Send(t, http.MethodDelete, path, nil) }

func marshal(t testing.TB, body any) []byte {
	t.Helper()
	data, err := jsonx.Marshal(body)
	if err != nil {
		t.Fatalf("a JSON body: %v", err)
	}
	return data
}

// Resp is a status, the headers and the body.
type Resp struct {
	Status int
	Header http.Header
	Body   []byte
}

// Expect fails t unless the status is want, and decodes the body into v when v is not nil.
func (r Resp) Expect(t testing.TB, want int, v any) Resp {
	t.Helper()
	if r.Status != want {
		t.Fatalf("expected %d, got %d with %s", want, r.Status, r.Body)
	}
	if v != nil {
		if err := json.Unmarshal(r.Body, v); err != nil {
			t.Fatalf("the body does not fit the type: %v: %s", err, r.Body)
		}
	}
	return r
}

// ExpectError fails t unless the status is want and the body is an error with this code.
func (r Resp) ExpectError(t testing.TB, want int, code string) Resp {
	t.Helper()
	r.Expect(t, want, nil)
	if got := r.Code(t); got != code {
		t.Fatalf("expected the code %s, got %s in %s", code, got, r.Body)
	}
	return r
}

// Code is the error code, after checking the body has the error shape.
func (r Resp) Code(t testing.TB) string {
	t.Helper()
	var body api.ErrorBody
	r.Expect(t, r.Status, &body)
	if body.Error.Code == "" {
		t.Fatalf("the body is no error: %s", r.Body)
	}
	return body.Error.Code
}

// Eventually calls check every 20 ms until it reports true or within has passed, and reports
// whether it did.
func Eventually(within time.Duration, check func() bool) bool {
	end := time.Now().Add(within)
	for {
		if check() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}
