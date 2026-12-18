// Package pushtest is the other end of Web Push, for tests: a browser, which holds the keys that
// open a note, and the push service a note goes through.
package pushtest

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Browser holds the keys of one subscription.
type Browser struct {
	private *ecdh.PrivateKey
	auth    []byte
}

// NewBrowser makes a browser with keys of its own.
func NewBrowser(t testing.TB) Browser {
	t.Helper()
	b := Browser{auth: make([]byte, 16)}
	_, _ = rand.Read(b.auth)
	var err error
	if b.private, err = ecdh.P256().GenerateKey(rand.Reader); err != nil {
		t.Fatal(err)
	}
	return b
}

// Subscription is what the browser gives an app, as JSON, for notes sent to endpoint.
func (b Browser) Subscription(t testing.TB, endpoint string) json.RawMessage {
	t.Helper()
	enc := base64.RawURLEncoding.EncodeToString
	s, err := json.Marshal(map[string]any{
		"endpoint": endpoint, "expirationTime": nil,
		"keys": map[string]string{"p256dh": enc(b.private.PublicKey().Bytes()), "auth": enc(b.auth)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Open decrypts a push message as a browser does (RFC 8291), and fails t when it cannot.
func (b Browser) Open(t testing.TB, body []byte) []byte {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(body) < 21 || len(body) < 21+int(body[20]) {
		t.Fatalf("a push message of %d bytes", len(body))
	}
	salt, size := body[:16], int(body[20])
	from, err := ecdh.P256().NewPublicKey(body[21 : 21+size])
	check(err)
	shared, err := b.private.ECDH(from)
	check(err)
	derive := func(secret, salt []byte, info string, n int) []byte {
		t.Helper()
		k, err := hkdf.Key(sha256.New, secret, salt, info, n)
		check(err)
		return k
	}
	ikm := derive(shared, b.auth, "WebPush: info\x00"+string(b.private.PublicKey().Bytes())+string(from.Bytes()), 32)
	block, err := aes.NewCipher(derive(ikm, salt, "Content-Encoding: aes128gcm\x00", 16))
	check(err)
	gcm, err := cipher.NewGCM(block)
	check(err)
	plain, err := gcm.Open(nil, derive(ikm, salt, "Content-Encoding: nonce\x00", 12), body[21+size:], nil)
	check(err)
	return plain[:len(plain)-1]
}

// Note is one push message as the service got it.
type Note struct {
	Header http.Header
	Body   []byte
}

// Service is a push service on this machine.
type Service struct {
	*httptest.Server
	mu     sync.Mutex
	got    []Note
	answer int
}

// StartService starts a push service, which stops when t ends.
func StartService(t testing.TB) *Service {
	s := &Service{answer: http.StatusCreated}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.got = append(s.got, Note{r.Header, body})
		// A sender must not follow it.
		w.Header().Set("Location", "http://127.0.0.1:1/elsewhere")
		w.WriteHeader(s.answer)
	}))
	t.Cleanup(s.Close)
	return s
}

// Answer sets the status the service gives from now on.
func (s *Service) Answer(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer = status
}

// Notes are the messages so far.
func (s *Service) Notes() []Note {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Note(nil), s.got...)
}
