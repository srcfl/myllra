package push

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Vapid is who sends the notes, to the push services: a key pair of the gateway's own and an address
// where its operator can be reached (RFC 8292). It prints without its private key.
type Vapid struct {
	key     *ecdsa.PrivateKey
	public  string
	subject string

	mu     sync.Mutex
	tokens map[string]vapidToken
}

type vapidToken struct {
	header string
	until  time.Time
}

const (
	// vapidLife is how long a token is good; a push service refuses one good for over 24 hours.
	vapidLife = 12 * time.Hour
	// vapidReuse is how long one is sent again, rather than signing one for every note.
	vapidReuse = 6 * time.Hour
)

// NewVapid takes the private key as `myllra-web vapid` prints it, base64url of its 32 bytes, and the
// operator's address, a mailto: or https: URL.
func NewVapid(private, subject string) (*Vapid, error) {
	raw, err := decode(strings.TrimSpace(private))
	if err != nil || len(raw) != 32 {
		return nil, errors.New("the VAPID private key is not 32 bytes in base64url; make one with myllra-web vapid")
	}
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
	if err != nil {
		return nil, errors.New("the VAPID private key is no P-256 key; make one with myllra-web vapid")
	}
	u, err := url.Parse(subject)
	if err != nil || !(u.Scheme == "mailto" && u.Opaque != "" || u.Scheme == "https" && u.Host != "") {
		return nil, errors.New("the VAPID subject must be a mailto: or https: address")
	}
	point, err := key.PublicKey.Bytes()
	if err != nil {
		return nil, err
	}
	return &Vapid{key: key, public: b64.EncodeToString(point), subject: subject, tokens: map[string]vapidToken{}}, nil
}

// NewVapidKey makes a key pair, both as base64url: the private key for the gateway's settings and the
// public one, which the gateway works out by itself.
func NewVapidKey() (private, public string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	raw, err := key.Bytes()
	if err != nil {
		return "", "", err
	}
	point, err := key.PublicKey.Bytes()
	if err != nil {
		return "", "", err
	}
	return b64.EncodeToString(raw), b64.EncodeToString(point), nil
}

// PublicKey is what a browser subscribes with.
func (v *Vapid) PublicKey() string { return v.public }

// String keeps the private key out of a log.
func (v *Vapid) String() string { return "push.Vapid{" + v.public + "}" }

// authorization is the Authorization header for a push to endpoint.
func (v *Vapid) authorization(endpoint string, now time.Time) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	audience := u.Scheme + "://" + u.Host
	v.mu.Lock()
	defer v.mu.Unlock()
	if t, ok := v.tokens[audience]; ok && now.Before(t.until) {
		return t.header, nil
	}
	claims, err := json.Marshal(map[string]any{"aud": audience, "exp": now.Add(vapidLife).Unix(), "sub": v.subject})
	if err != nil {
		return "", err
	}
	input := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + b64.EncodeToString(claims)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, v.key, digest[:])
	if err != nil {
		return "", err
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	header := "vapid t=" + input + "." + b64.EncodeToString(signature) + ", k=" + v.public
	if len(v.tokens) > 64 {
		clear(v.tokens) // only known services get here, but a host name below one may be anything
	}
	v.tokens[audience] = vapidToken{header: header, until: now.Add(vapidReuse)}
	return header, nil
}
