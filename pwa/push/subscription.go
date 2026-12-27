package push

import (
	"crypto/ecdh"
	"errors"
	"net/url"
	"strings"
)

// Subscription is a browser's PushSubscription as its toJSON gives it.
type Subscription struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

// maxEndpoint keeps a sealed grant within Myllra's limit for an Authorization header.
const maxEndpoint = 1024

// services are the push services of the browsers the app runs in. A subscription comes from the
// caller, and the gateway posts to its endpoint: any other host would let a caller aim the gateway
// at an address of their choice, one inside the network too. A name that starts with a dot holds
// every host below it.
var services = []string{
	".push.apple.com",            // Safari, and every browser on iOS
	"fcm.googleapis.com",         // Chrome, Edge on Android, Samsung Internet, Opera, Brave
	".push.services.mozilla.com", // Firefox
	".notify.windows.com",        // Edge on Windows
}

// ErrSubscription is for a subscription the gateway does not send to.
var ErrSubscription = errors.New("this push subscription is not from a browser's push service")

// Check reports whether s is whole and goes to a push service that is known. anyHost is for tests,
// whose push service is on this machine.
func (s *Subscription) Check(anyHost bool) error {
	if len(s.Endpoint) > maxEndpoint {
		return ErrSubscription
	}
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return ErrSubscription
	}
	if !anyHost && (u.Scheme != "https" || u.Port() != "" || !knownService(u.Hostname())) {
		return ErrSubscription
	}
	if _, _, err := s.secrets(); err != nil {
		return ErrSubscription
	}
	return nil
}

func knownService(host string) bool {
	host = strings.ToLower(host)
	for _, s := range services {
		if host == s || strings.HasPrefix(s, ".") && strings.HasSuffix(host, s) {
			return true
		}
	}
	return false
}

// secrets are the browser's public key and its shared secret.
func (s *Subscription) secrets() (*ecdh.PublicKey, []byte, error) {
	point, err := decode(s.Keys.P256dh)
	if err != nil {
		return nil, nil, err
	}
	public, err := ecdh.P256().NewPublicKey(point)
	if err != nil {
		return nil, nil, err
	}
	auth, err := decode(s.Keys.Auth)
	if err != nil {
		return nil, nil, err
	}
	if len(auth) != 16 {
		return nil, nil, errors.New("push: the auth secret is not 16 bytes")
	}
	return public, auth, nil
}

// decode reads base64url, with padding or without: browsers differ.
func decode(s string) ([]byte, error) { return b64.DecodeString(strings.TrimRight(s, "=")) }
