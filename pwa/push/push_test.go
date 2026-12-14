package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
)

var noon = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// browser is the other end: it holds the keys that only a browser has.
type browser struct {
	private *ecdh.PrivateKey
	auth    []byte
}

func newBrowser() browser {
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	return browser{must(ecdh.P256().GenerateKey(rand.Reader)), auth}
}

func (b browser) subscription(endpoint string) Subscription {
	s := Subscription{Endpoint: endpoint}
	s.Keys.P256dh = b64.EncodeToString(b.private.PublicKey().Bytes())
	s.Keys.Auth = b64.EncodeToString(b.auth)
	return s
}

// open decrypts a push message as a browser does.
func (b browser) open(t *testing.T, body []byte) []byte {
	t.Helper()
	salt, size := body[:16], int(body[20])
	from := must(ecdh.P256().NewPublicKey(body[21 : 21+size]))
	shared := must(b.private.ECDH(from))
	info := "WebPush: info\x00" + string(b.private.PublicKey().Bytes()) + string(from.Bytes())
	ikm := must(hkdf.Key(sha256.New, shared, b.auth, info, 32))
	key := must(hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16))
	nonce := must(hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12))
	plain, err := must(cipher.NewGCM(must(aes.NewCipher(key)))).Open(nil, nonce, body[21+size:], nil)
	if err != nil {
		t.Fatal(err)
	}
	return plain[:len(plain)-1]
}

// The example of RFC 8291, section 5 and appendix A, to the byte.
func TestEncryptGivesTheExampleOfTheRFC(t *testing.T) {
	var s Subscription
	s.Keys.P256dh = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	s.Keys.Auth = "BTBZMqHH6r4Tts7J_aSIgg"
	sender := must(ecdh.P256().NewPrivateKey(must(decode("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))))
	got, err := encryptWith(&s, []byte("When I grow up, I want to be a watermelon"), sender, must(decode("DGv6ra1nlYgDCS1FRnbzlw")))
	if err != nil {
		t.Fatal(err)
	}
	const want = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_" +
		"yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if b64.EncodeToString(got) != want {
		t.Errorf("got  %s\nwant %s", b64.EncodeToString(got), want)
	}
}

func TestEncryptTakesUpToOneRecord(t *testing.T) {
	b := newBrowser()
	s := b.subscription("https://fcm.googleapis.com/x")
	full := make([]byte, MaxPayload)
	body, err := encrypt(&s, full)
	if err != nil || len(body) != recordSize {
		t.Fatalf("%d bytes, %v", len(body), err)
	}
	if got := b.open(t, body); len(got) != MaxPayload {
		t.Errorf("the browser read %d bytes", len(got))
	}
	if _, err := encrypt(&s, make([]byte, MaxPayload+1)); err == nil {
		t.Error("took more than fits")
	}
}

func TestOnlyPushServicesAreSentTo(t *testing.T) {
	b := newBrowser()
	for endpoint, ok := range map[string]bool{
		"https://web.push.apple.com/QGuQyavXutnMH":                       true,
		"https://fcm.googleapis.com/fcm/send/abc:def":                    true,
		"https://updates.push.services.mozilla.com/wpush/v2/gAAA":        true,
		"https://wns2-par02p.notify.windows.com/w/?token=BQYAAA":         true,
		"http://fcm.googleapis.com/fcm/send/abc":                         false,
		"https://fcm.googleapis.com:8443/fcm/send/abc":                   false,
		"https://fcm.googleapis.com.evil.example/fcm":                    false,
		"https://evilfcm.googleapis.com/fcm":                             false,
		"https://push.apple.com.evil.example/x":                          false,
		"https://evilpush.apple.com/x":                                   false,
		"https://user@fcm.googleapis.com/fcm":                            false,
		"https://127.0.0.1/x":                                            false,
		"https://169.254.169.254/latest/meta-data":                       false,
		"https://[::1]/x":                                                false,
		"https://localhost/x":                                            false,
		"file:///etc/passwd":                                             false,
		"":                                                               false,
		"https://fcm.googleapis.com/" + strings.Repeat("a", maxEndpoint): false,
	} {
		s := b.subscription(endpoint)
		if got := s.Check(false) == nil; got != ok {
			t.Errorf("%.60s: taken %v, want %v", endpoint, got, ok)
		}
	}
	s := b.subscription("https://fcm.googleapis.com/x")
	s.Keys.Auth = "c2hvcnQ"
	if s.Check(false) == nil {
		t.Error("took a short auth secret")
	}
	s = b.subscription("https://fcm.googleapis.com/x")
	s.Keys.P256dh = b64.EncodeToString(append([]byte{4}, make([]byte, 64)...))
	if s.Check(false) == nil {
		t.Error("took a point that is not on the curve")
	}
}

func TestSealedGrantsOpenOnlyUnderTheirSecret(t *testing.T) {
	now, next, other := must(NewKeys("the secret now")), must(NewKeys("a newer secret", "the secret now")), must(NewKeys("someone else's"))
	g := Grant{Subscription: newBrowser().subscription("https://fcm.googleapis.com/x"), Prefs: Prefs{Mentions: true}, Owner: "alice", At: noon}
	token, secret, err := now.Seal(g)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(token, "fcm") || len(secret) < 8 {
		t.Error("the token shows what it holds, or the secret is short")
	}
	for name, k := range map[string]*Keys{"the same": now, "a changed secret": next} {
		got, s, err := k.Open(token)
		if err != nil || got.Owner != "alice" || got.Subscription != g.Subscription || !got.At.Equal(noon) || s != secret {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
	if _, _, err := other.Open(token); err == nil {
		t.Error("another gateway opened it")
	}
	for i := range len(token) {
		flipped := []byte(token)
		flipped[i] ^= 1
		if string(flipped) == token {
			continue
		}
		if got, _, err := now.Open(string(flipped)); err == nil && i < len(token)-1 {
			t.Fatalf("opened a changed token (at %d): %+v", i, got)
		}
	}
	for _, bad := range []string{"", "AQ", strings.Repeat("A", MaxToken+1), "not base64!"} {
		if _, _, err := now.Open(bad); err == nil {
			t.Errorf("opened %.20q", bad)
		}
	}
	g.Subscription.Endpoint += strings.Repeat("a", 2000)
	if _, _, err := now.Seal(g); err == nil {
		t.Error("sealed more than Myllra takes")
	}
	if _, err := NewKeys("", ""); err == nil {
		t.Error("made keys of nothing")
	}
}

func TestVapid(t *testing.T) {
	private, public, err := NewVapidKey()
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewVapid(private, "mailto:ops@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if v.PublicKey() != public {
		t.Error("the public key is not the one that was made")
	}
	if strings.Contains(fmt.Sprintf("%v %+v", v, v), private) {
		t.Error("it prints its private key")
	}
	header, err := v.authorization("https://web.push.apple.com/secret-path", noon)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(header, "secret-path") {
		t.Error("the header names the endpoint's path")
	}
	token, key, _ := strings.Cut(strings.TrimPrefix(header, "vapid t="), ", k=")
	parts := strings.Split(token, ".")
	if key != public || len(parts) != 3 {
		t.Fatalf("%s", header)
	}
	var claims struct {
		Aud, Sub string
		Exp      int64
	}
	if err := json.Unmarshal(must(b64.DecodeString(parts[1])), &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Aud != "https://web.push.apple.com" || claims.Sub != "mailto:ops@example.com" ||
		claims.Exp <= noon.Unix() || claims.Exp > noon.Add(24*time.Hour).Unix() {
		t.Errorf("%+v", claims)
	}
	point := must(ecdsa.ParseUncompressedPublicKey(elliptic.P256(), must(b64.DecodeString(key))))
	digest, sig := sha256.Sum256([]byte(parts[0]+"."+parts[1])), must(b64.DecodeString(parts[2]))
	if !ecdsa.Verify(point, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("the signature is wrong")
	}
	if again, _ := v.authorization("https://web.push.apple.com/other", noon.Add(time.Hour)); again != header {
		t.Error("signed again for the same service")
	}
	if later, _ := v.authorization("https://web.push.apple.com/other", noon.Add(7*time.Hour)); later == header {
		t.Error("kept an old token")
	}
	for _, bad := range [][2]string{{"", "mailto:a@b.c"}, {"short", "mailto:a@b.c"}, {private, ""}, {private, "ops@example.com"}, {private, "http://example.com"},
		{b64.EncodeToString(make([]byte, 32)), "mailto:a@b.c"}} {
		if _, err := NewVapid(bad[0], bad[1]); err == nil {
			t.Errorf("took %q", bad[1])
		} else if bad[0] != "" && strings.Contains(err.Error(), bad[0]) {
			t.Error("the error shows the key")
		}
	}
}

func agent(handle, owner, session string) api.Author {
	return api.Author{Kind: api.AuthorAgent, Handle: handle, Owner: owner, Session: session}
}

func message(id int64, channel, text string, why ...api.Why) api.Message {
	return api.Message{ID: id, Channel: channel, Text: text, Author: agent("bob-claude", "bob", "desk/repo"), Why: why, CreatedAt: noon}
}

func TestWhoIsToldOfWhat(t *testing.T) {
	standard := Prefs{Mentions: true, Replies: true, Asks: true}
	ask := func(m api.Message) api.Message { m.Ask = true; return m }
	from := func(m api.Message, a api.Author) api.Message { m.Author = a; return m }
	external := func(m api.Message) api.Message { m.UntrustedExternal = true; return m }
	for name, c := range map[string]struct {
		prefs Prefs
		m     api.Message
		want  bool
	}{
		"a mention":                        {standard, message(1, "general", "@alice", api.WhyMention), true},
		"a mention, not wanted":            {Prefs{Replies: true}, message(1, "general", "@alice", api.WhyMention), false},
		"an answer":                        {standard, message(1, "general", "yes", api.WhyReply), true},
		"an ask in the own channel":        {standard, ask(message(1, "own-alice", "who?", api.WhyOwn)), true},
		"a post in the own channel":        {standard, message(1, "own-alice", "done", api.WhyOwn), false},
		"a post in the own channel, asked": {Prefs{Own: true}, message(1, "own-alice", "done", api.WhyOwn), true},
		"a mention counts as one only":     {Prefs{Own: true}, message(1, "own-alice", "@alice", api.WhyOwn, api.WhyMention), false},
		"a followed channel":               {standard, message(1, "general", "hi", api.WhyFollow), false},
		"a followed channel, asked":        {Prefs{Follow: true}, message(1, "general", "hi", api.WhyFollow), true},
		"a partner":                        {standard, external(message(1, "partner-x", "@alice", api.WhyMention)), false},
		"a partner, asked":                 {Prefs{Mentions: true, External: true}, external(message(1, "partner-x", "@alice", api.WhyMention)), true},
		"her own words from her phone":     {standard, from(message(1, "own-alice", "@alice", api.WhyMention), agent("alice-claude", "alice", "phone-1/web")), false},
		"her own words from the terminal":  {standard, from(message(1, "own-alice", "@alice", api.WhyMention), agent("alice-claude", "alice", "laptop/x/tui")), false},
		"her own agent":                    {standard, from(message(1, "own-alice", "@alice", api.WhyMention), agent("alice-codex", "alice", "laptop/x")), true},
		"another person's phone":           {standard, from(message(1, "general", "@alice", api.WhyMention), agent("bob-claude", "bob", "phone-2/web")), true},
		"no reason":                        {standard, message(1, "general", "hi"), false},
	} {
		g := Grant{Prefs: c.prefs, Owner: "alice", At: noon.Add(-time.Hour)}
		d := api.WebhookDelivery{Messages: []api.Message{c.m}}
		if got := len(Compose(&g, &d, "https://app.example", noon.Add(time.Minute))); got != map[bool]int{true: 1}[c.want] {
			t.Errorf("%s: %d notes", name, got)
		}
	}
	g := Grant{Prefs: standard, At: noon.Add(-time.Hour)}
	for name, change := range map[string]func(*api.Message){
		"redacted":            func(m *api.Message) { m.Redacted = true },
		"older than the app":  func(m *api.Message) { m.CreatedAt = noon.Add(-2 * time.Hour) },
		"of yesterday's news": func(m *api.Message) { m.CreatedAt = noon.Add(-30 * time.Minute) },
	} {
		m := message(1, "general", "@alice", api.WhyMention)
		change(&m)
		d := api.WebhookDelivery{Messages: []api.Message{m}}
		if got := Compose(&g, &d, "https://app.example", noon.Add(6*time.Hour)); len(got) != 0 {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestWordingOfNotes(t *testing.T) {
	g := Grant{Prefs: Prefs{Mentions: true, Asks: true, Own: true, External: true}, Owner: "alice"}
	one := func(m api.Message) Note {
		t.Helper()
		got := Compose(&g, &api.WebhookDelivery{Messages: []api.Message{m}}, "https://app.example", noon)
		if len(got) != 1 {
			t.Fatalf("%+v", got)
		}
		return got[0]
	}
	n := one(message(41, "general", "@alice is\nthe till‮ fixed?\x1b[31m", api.WhyMention))
	if n.Title != "bob-claude in #general" || n.Body != "@alice is the till fixed?[31m" || n.Navigate != "https://app.example/c/general/41" || n.Tag != "m41" || !n.Urgent {
		t.Errorf("%+v", n)
	}
	m := message(42, "own-alice", "@alice [relayed from #own-bob, message 40] @alice lunch?", api.WhyMention)
	m.Author.Session, m.RelayedFrom = "phone-1/web", &api.RelayedFrom{Channel: "own-bob"}
	if n = one(m); n.Title != "bob" || n.Body != "@alice lunch?" {
		t.Errorf("%+v", n)
	}
	m = message(43, "own-alice", "deploy?", api.WhyOwn)
	m.Ask = true
	if n = one(m); n.Title != "bob-claude asks in your own channel" {
		t.Errorf("%+v", n)
	}
	m = message(44, "ci", strings.Repeat("å", 1000), api.WhyMention)
	m.Author, m.UntrustedExternal = api.Author{Kind: api.AuthorHook, Name: "ci", Owner: "bob"}, true
	if n = one(m); n.Title != "External: ci in #ci" || len([]rune(n.Body)) != maxBody {
		t.Errorf("%+v", n)
	}
	g.Prefs.HideText = true
	if n = one(message(45, "general", "@alice the secret", api.WhyMention)); strings.Contains(n.Body, "secret") {
		t.Errorf("%+v", n)
	}
	var many []api.Message
	for i := range 5 {
		many = append(many, message(int64(50+i), []string{"general", "ops"}[i%2], "@alice", api.WhyMention))
	}
	got := Compose(&g, &api.WebhookDelivery{Messages: many}, "https://app.example", noon)
	if len(got) != 1 || got[0].Title != "5 new messages" || got[0].Body != "#general 3 · #ops 2" || got[0].Navigate != "https://app.example/all" {
		t.Errorf("%+v", got)
	}
	// The longest note there can be fits, whatever JSON makes of it.
	n = Note{Title: strings.Repeat("\"", 160), Body: strings.Repeat("𝕏", maxBody), Navigate: "https://app.example/c/" + strings.Repeat("a", 200), Tag: "m1"}
	if b := must(n.payload()); len(b) > MaxPayload {
		t.Errorf("%d bytes", len(b))
	}
}

// service is a browser's push service.
type service struct {
	*httptest.Server
	mu     sync.Mutex
	got    []*http.Request
	bodies [][]byte
	answer int
}

func startService(t *testing.T) *service {
	s := &service{answer: http.StatusCreated}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.got, s.bodies = append(s.got, r), append(s.bodies, body)
		w.Header().Set("Location", "http://127.0.0.1:1/elsewhere")
		w.WriteHeader(s.answer)
	}))
	t.Cleanup(s.Close)
	return s
}

func TestHook(t *testing.T) {
	svc, b := startService(t), newBrowser()
	private, _, _ := NewVapidKey()
	keys := must(NewKeys("the gateway's secret"))
	var log strings.Builder
	h := &Hook{Keys: keys, Sender: NewSender(must(NewVapid(private, "https://example.com")), true), App: "https://app.example",
		Log: slog.New(slog.NewTextHandler(&log, nil)), Now: func() time.Time { return noon }}
	token, secret, err := keys.Seal(Grant{Subscription: b.subscription(svc.URL + "/send/private-path"), Prefs: Prefs{Mentions: true}, Owner: "alice", At: noon.Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	body := jsonx.MustMarshal(api.WebhookDelivery{WebhookID: 7, Agent: "alice-claude", Session: "phone-1/web",
		Messages: []api.Message{message(41, "general", "@alice hello", api.WhyMention), message(42, "general", "quiet", api.WhyFollow)}})
	post := func(change func(*http.Request)) int {
		t.Helper()
		r := httptest.NewRequest("POST", "/push/hook", strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set(api.WebhookTimestampHeader, strconv.FormatInt(noon.Unix(), 10))
		r.Header.Set(api.WebhookSignatureHeader, api.WebhookSignature(secret, noon.Unix(), body))
		if change != nil {
			change(r)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}

	if got := post(nil); got != http.StatusNoContent {
		t.Fatalf("%d", got)
	}
	if len(svc.got) != 1 {
		t.Fatalf("%d notes were sent, want one", len(svc.got))
	}
	r := svc.got[0]
	for name, want := range map[string]string{"Content-Encoding": "aes128gcm", "Urgency": "high", "Topic": "m41", "Ttl": "86400"} {
		if got := r.Header.Get(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "vapid t=") {
		t.Error("it does not say who sends")
	}
	const want = `{"web_push":8030,"notification":{"title":"bob-claude in #general","body":"@alice hello","navigate":"https://app.example/c/general/41","tag":"m41","silent":false}}`
	if got := string(b.open(t, svc.bodies[0])); got != want {
		t.Errorf("the browser reads %s", got)
	}

	for name, change := range map[string]func(*http.Request){
		"no token":       func(r *http.Request) { r.Header.Del("Authorization") },
		"another token":  func(r *http.Request) { r.Header.Set("Authorization", "Bearer AAAA") },
		"no signature":   func(r *http.Request) { r.Header.Del(api.WebhookSignatureHeader) },
		"a changed body": func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader(string(body) + " ")) },
		"an old post": func(r *http.Request) {
			old := noon.Add(-6 * time.Minute).Unix()
			r.Header.Set(api.WebhookTimestampHeader, strconv.FormatInt(old, 10))
			r.Header.Set(api.WebhookSignatureHeader, api.WebhookSignature(secret, old, body))
		},
	} {
		if got := post(change); got != http.StatusUnauthorized {
			t.Errorf("%s: %d", name, got)
		}
	}
	if len(svc.got) != 1 {
		t.Error("a refused post sent a note")
	}

	for answer, want := range map[int]int{201: 204, 400: 204, 413: 204, 307: 204, 403: 410, 404: 410, 410: 410, 429: 503, 500: 503} {
		svc.answer = answer
		if got := post(nil); got != want {
			t.Errorf("the push service says %d: %d, want %d", answer, got, want)
		}
	}
	svc.Close()
	if got := post(nil); got != http.StatusServiceUnavailable {
		t.Errorf("the push service is away: %d", got)
	}
	if strings.Contains(log.String(), "private-path") || strings.Contains(log.String(), token) || strings.Contains(log.String(), "hello") {
		t.Errorf("the log tells too much: %s", log.String())
	}
}

func TestSendChecksTheServiceAgain(t *testing.T) {
	private, _, _ := NewVapidKey()
	s := NewSender(must(NewVapid(private, "https://example.com")), false)
	sub := newBrowser().subscription("http://127.0.0.1:1/x")
	if err := s.Send(t.Context(), &sub, &Note{Title: "x"}); !errors.Is(err, ErrGone) {
		t.Errorf("%v", err)
	}
}
