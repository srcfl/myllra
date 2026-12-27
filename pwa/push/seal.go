package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

var b64 = base64.RawURLEncoding

// Prefs is what a person wants one device to tell them of.
type Prefs struct {
	// Mentions are messages that name the person or the agent the app signed in as.
	Mentions bool `json:"mentions"`
	// Replies answer what was written on this device.
	Replies bool `json:"replies"`
	// Asks are asks in the person's own channel.
	Asks bool `json:"asks"`
	// Own is every other post in the person's own channel.
	Own bool `json:"own"`
	// Follow is what comes only because the agent follows the channel.
	Follow bool `json:"follow"`
	// External lets in messages from partner organisations, by the rules above.
	External bool `json:"external"`
	// HideText leaves the message's text out of the note.
	HideText bool `json:"hide_text"`
}

// Grant is what a sealed token holds: where a device's notes go, and which.
type Grant struct {
	Subscription Subscription `json:"s"`
	Prefs        Prefs        `json:"p"`
	// Owner is the person's handle, to tell what they wrote themselves on another device.
	Owner string `json:"o"`
	// At is when it was sealed. Messages from before it are old news for this device.
	At time.Time `json:"t"`
}

// Keys seal and open grants. The first key seals; every key opens, so that a secret can be changed
// without losing the devices that were set up under the one before.
type Keys struct{ all []keyPair }

type keyPair struct {
	seal cipher.AEAD
	hook []byte
}

const sealedVersion = 1

// sealedFor binds a token to its use, so that no other sealed value of the gateway passes for one.
var sealedFor = []byte("myllra-web push grant v1")

// NewKeys derives the keys from the gateway's secrets, the one in use first. An empty secret is left
// out.
func NewKeys(secrets ...string) (*Keys, error) {
	k := &Keys{}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		sealKey, err := hkdf.Key(sha256.New, []byte(secret), nil, "myllra-web/push/seal/v1", 32)
		if err != nil {
			return nil, err
		}
		hookKey, err := hkdf.Key(sha256.New, []byte(secret), nil, "myllra-web/push/hook/v1", 32)
		if err != nil {
			return nil, err
		}
		block, err := aes.NewCipher(sealKey)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		k.all = append(k.all, keyPair{seal: aead, hook: hookKey})
	}
	if len(k.all) == 0 {
		return nil, errors.New("push: no secret to derive keys from")
	}
	return k, nil
}

// MaxToken is the longest token Seal gives: Myllra takes an Authorization of 2048 characters, and
// "Bearer " comes before it.
const MaxToken = 2048 - len("Bearer ")

// Seal gives g as a token, and the secret of the webhook that carries it.
func (k *Keys) Seal(g Grant) (token, secret string, err error) {
	plain, err := json.Marshal(g)
	if err != nil {
		return "", "", err
	}
	key := k.all[0]
	sealed := make([]byte, 1+key.seal.NonceSize(), 1+key.seal.NonceSize()+len(plain)+key.seal.Overhead())
	sealed[0] = sealedVersion
	if _, err := rand.Read(sealed[1:]); err != nil {
		return "", "", err
	}
	sealed = key.seal.Seal(sealed, sealed[1:1+key.seal.NonceSize()], plain, sealedFor)
	token = b64.EncodeToString(sealed)
	if len(token) > MaxToken {
		return "", "", errors.New("push: the subscription is too long to keep")
	}
	return token, key.secret(token), nil
}

// secret is the webhook secret that goes with a token.
func (p keyPair) secret(token string) string {
	mac := hmac.New(sha256.New, p.hook)
	mac.Write([]byte(token))
	return hex.EncodeToString(mac.Sum(nil))
}

// ErrToken is for a token that none of the keys sealed.
var ErrToken = errors.New("push: this is no token of ours")

// Open gives back what Seal sealed, and the secret that signs posts which carry the token.
func (k *Keys) Open(token string) (Grant, string, error) {
	var g Grant
	if len(token) > MaxToken {
		return g, "", ErrToken
	}
	sealed, err := b64.DecodeString(token)
	if err != nil {
		return g, "", ErrToken
	}
	for _, key := range k.all {
		n := key.seal.NonceSize()
		if len(sealed) < 1+n || sealed[0] != sealedVersion {
			return g, "", ErrToken
		}
		plain, err := key.seal.Open(nil, sealed[1:1+n], sealed[1+n:], sealedFor)
		if err != nil {
			continue
		}
		if err := json.Unmarshal(plain, &g); err != nil {
			return Grant{}, "", ErrToken
		}
		return g, key.secret(token), nil
	}
	return g, "", ErrToken
}
