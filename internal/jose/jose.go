package jose

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	_ "crypto/sha256" // SHA-256 for ES256, RS256 and PS256
	_ "crypto/sha512" // SHA-384 for ES384, RS384 and PS384
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/jsonx"
)

const (
	// JWKSTTL is how long a fetched key set is used before it is fetched again.
	JWKSTTL = 300 * time.Second
	// ClockSkew is how far exp, nbf and iat may be off.
	ClockSkew = 30 * time.Second
	// MaxTokenBytes is the longest token Verify reads: 16 KiB. A longer one is refused before
	// any part of it is decoded. Identity providers' tokens are a few KiB at most, even with
	// many claims; a header or payload far longer is no token but an attempt to make the
	// server decode and parse it.
	MaxTokenBytes = 16 << 10
)

// JWK is one key of a key set. Every member but kty may be missing.
//
// It reads as serde read the Rust Jwk: members by their exact names, unknown ones (x5c, x5t,
// ...) skipped, kty a string that must be there, and every other member a string or null.
// Anything else makes the whole key set unreadable.
type JWK struct {
	Kty string  `json:"kty"`
	Kid *string `json:"kid,omitempty"`
	Alg *string `json:"alg,omitempty"`
	Use *string `json:"use,omitempty"`
	Crv *string `json:"crv,omitempty"`
	X   *string `json:"x,omitempty"`
	Y   *string `json:"y,omitempty"`
	N   *string `json:"n,omitempty"`
	E   *string `json:"e,omitempty"`
}

// JWKS is a key set: an object whose keys member is an array of keys.
type JWKS struct {
	Keys []JWK `json:"keys"`
}

// Header is a JWS header: alg, which must be a string, and kid, a string or null. Typ is kept
// when it is a string and never makes a header unreadable, since the Rust build did not read it.
type Header struct {
	Alg string  `json:"alg"`
	Kid *string `json:"kid,omitempty"`
	Typ *string `json:"typ,omitempty"`
}

// The texts of a token that does not verify, as the Rust build's 401s word them.
const (
	reasonMalformed        = "Malformed bearer token."
	reasonTooLong          = "Bearer token is too long."
	reasonHeaderEncoding   = "Invalid token header encoding."
	reasonHeaderJSON       = "Invalid token header JSON."
	reasonAlg              = "Unsupported or insecure token signature algorithm."
	reasonSignatureEncoded = "Invalid token signature encoding."
	reasonSignatureMiss    = "Token signature could not be verified."
	reasonPayloadEncoding  = "Invalid token payload encoding."
	reasonPayloadJSON      = "Invalid token payload JSON."
)

// VerifyError says why a token did not verify. Its text never holds the token.
//
// Reason is the sentence the external OAuth validator answers 401 with. When no key of the set
// verified the signature (IsSignatureMiss), the set may be stale: fetch it again and retry once
// before giving up.
type VerifyError struct {
	Reason string
	// miss is Rust's JwtVerifyError::SignatureMiss: every other reason is JwtVerifyError::Invalid.
	miss bool
}

func (e *VerifyError) Error() string { return e.Reason }

// IsSignatureMiss reports whether err from Verify means that no key of the set verified the
// signature, as opposed to a malformed token or an unsupported algorithm. Any other error from
// Verify is a *VerifyError whose Reason is the Rust 401 text ("Malformed bearer token.", ...).
func IsSignatureMiss(err error) bool {
	var ve *VerifyError
	return errors.As(err, &ve) && ve.miss
}

func invalid(reason string) (jsonx.Value, error) { return jsonx.Value{}, &VerifyError{Reason: reason} }

// supportedAlgs are the algorithms this package verifies. HS*, none and the 512-bit variants
// are refused before any key is tried.
var supportedAlgs = map[string]bool{
	"ES256": true, "ES384": true, "EdDSA": true,
	"RS256": true, "RS384": true, "PS256": true, "PS384": true,
}

// IsSupportedAlg reports whether alg is one this package verifies.
func IsSupportedAlg(alg string) bool { return supportedAlgs[alg] }

// Verify checks a compact JWS against keys and returns its payload. It checks only the
// signature; claims are the caller's. A token longer than MaxTokenBytes is refused first.
// Then the order of the checks is the Rust build's, since each one has its own text: the
// shape, the header, the algorithm, the signature's encoding, the signature, and only then the
// payload.
func Verify(token string, keys []JWK) (jsonx.Value, error) {
	if len(token) > MaxTokenBytes {
		return invalid(reasonTooLong)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return invalid(reasonMalformed)
	}
	headerBytes, err := decodeSegment(parts[0])
	if err != nil {
		return invalid(reasonHeaderEncoding)
	}
	header, err := parseHeader(headerBytes)
	if err != nil {
		return invalid(reasonHeaderJSON)
	}
	if !IsSupportedAlg(header.Alg) {
		return invalid(reasonAlg)
	}
	sig, err := decodeSegment(parts[2])
	if err != nil {
		return invalid(reasonSignatureEncoded)
	}
	signingInput := token[:len(parts[0])+1+len(parts[1])]
	if !verifyWithKeys(keys, header, []byte(signingInput), sig) {
		return jsonx.Value{}, &VerifyError{Reason: reasonSignatureMiss, miss: true}
	}
	payloadBytes, err := decodeSegment(parts[1])
	if err != nil {
		return invalid(reasonPayloadEncoding)
	}
	payload, err := jsonx.Parse(payloadBytes)
	if err != nil {
		return invalid(reasonPayloadJSON)
	}
	return payload, nil
}

// decodeSegment is base64url without padding, as the base64 crate's URL_SAFE_NO_PAD decodes it:
// no '=', no line breaks (which Go's decoder would skip), and no stray bits in the last
// character.
func decodeSegment(s string) ([]byte, error) {
	if strings.ContainsAny(s, "\r\n") {
		return nil, errors.New("base64: line break")
	}
	return base64.RawURLEncoding.Strict().DecodeString(s)
}

// verifyWithKeys tries every key that may have made the signature: the header's kid when it
// names one, a use of sig when the key says, the header's alg when the key names one.
func verifyWithKeys(keys []JWK, header Header, message, sig []byte) bool {
	for i := range keys {
		jwk := &keys[i]
		if header.Kid != nil && (jwk.Kid == nil || *jwk.Kid != *header.Kid) {
			continue
		}
		if jwk.Use != nil && *jwk.Use != "sig" {
			continue
		}
		if jwk.Alg != nil && *jwk.Alg != header.Alg {
			continue
		}
		if verifyWithJWK(jwk, header.Alg, message, sig) {
			return true
		}
	}
	return false
}

// verifyWithJWK checks sig over message with one key, for an algorithm that fits its kty.
func verifyWithJWK(jwk *JWK, alg string, message, sig []byte) bool {
	switch {
	case alg == "ES256" && jwk.Kty == "EC":
		return verifyEC(jwk, "P-256", elliptic.P256(), 32, crypto.SHA256, message, sig)
	case alg == "ES384" && jwk.Kty == "EC":
		return verifyEC(jwk, "P-384", elliptic.P384(), 48, crypto.SHA384, message, sig)
	case alg == "EdDSA" && jwk.Kty == "OKP":
		return verifyEd25519(jwk, message, sig)
	case jwk.Kty == "RSA":
		switch alg {
		case "RS256":
			return verifyRSA(jwk, crypto.SHA256, false, message, sig)
		case "RS384":
			return verifyRSA(jwk, crypto.SHA384, false, message, sig)
		case "PS256":
			return verifyRSA(jwk, crypto.SHA256, true, message, sig)
		case "PS384":
			return verifyRSA(jwk, crypto.SHA384, true, message, sig)
		}
	}
	return false
}

// verifyEC checks a fixed-size ECDSA signature (r || s, each size bytes), as aws-lc's
// ECDSA_P256_SHA256_FIXED and ECDSA_P384_SHA384_FIXED do. The key's x and y must be exactly
// size bytes and a point on the curve.
func verifyEC(jwk *JWK, crv string, curve elliptic.Curve, size int, hash crypto.Hash, message, sig []byte) bool {
	if jwk.Crv == nil || *jwk.Crv != crv || jwk.X == nil || jwk.Y == nil {
		return false
	}
	x, errX := decodeSegment(*jwk.X)
	y, errY := decodeSegment(*jwk.Y)
	if errX != nil || errY != nil || len(x) != size || len(y) != size {
		return false
	}
	point := make([]byte, 0, 1+2*size)
	point = append(point, 0x04)
	point = append(point, x...)
	point = append(point, y...)
	pub, err := ecdsa.ParseUncompressedPublicKey(curve, point)
	if err != nil || len(sig) != 2*size {
		return false
	}
	r := new(big.Int).SetBytes(sig[:size])
	s := new(big.Int).SetBytes(sig[size:])
	return ecdsa.Verify(pub, digest(hash, message), r, s)
}

// verifyEd25519 checks an Ed25519 signature with a key whose x is the 32-byte public key.
func verifyEd25519(jwk *JWK, message, sig []byte) bool {
	if jwk.Crv == nil || *jwk.Crv != "Ed25519" || jwk.X == nil {
		return false
	}
	x, err := decodeSegment(*jwk.X)
	if err != nil || len(x) != ed25519.PublicKeySize {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(x), message, sig)
}

// RSA moduli outside 2048 to 8192 bits are refused, as aws-lc's RSA_*_2048_8192_* do; so is a
// public exponent wider than aws-lc takes (33 bits). Go itself also refuses an even exponent and
// one above 2^31-1.
const (
	minRSABits         = 2048
	maxRSABits         = 8192
	maxRSAExponentBits = 33
)

// verifyRSA checks an RSASSA-PKCS1-v1_5 signature, or RSASSA-PSS with MGF1 of the same hash and
// a salt as long as the hash, against a key given by n and e.
func verifyRSA(jwk *JWK, hash crypto.Hash, pss bool, message, sig []byte) bool {
	if jwk.N == nil || jwk.E == nil {
		return false
	}
	nRaw, errN := decodeSegment(*jwk.N)
	eRaw, errE := decodeSegment(*jwk.E)
	if errN != nil || errE != nil {
		return false
	}
	n := new(big.Int).SetBytes(nRaw)
	e := new(big.Int).SetBytes(eRaw)
	if n.BitLen() < minRSABits || n.BitLen() > maxRSABits || e.BitLen() > maxRSAExponentBits {
		return false
	}
	pub := &rsa.PublicKey{N: n, E: int(e.Int64())}
	d := digest(hash, message)
	if pss {
		return rsa.VerifyPSS(pub, hash, d, sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}) == nil
	}
	return rsa.VerifyPKCS1v15(pub, hash, d, sig) == nil
}

func digest(hash crypto.Hash, message []byte) []byte {
	h := hash.New()
	h.Write(message)
	return h.Sum(nil)
}

// ---- reading keys and headers as serde did ----

// UnmarshalJSON reads a key set: an object with a keys array of keys.
func (s *JWKS) UnmarshalJSON(data []byte) error {
	v, err := jsonx.Parse(data)
	if err != nil {
		return err
	}
	obj, ok := v.AsObject()
	if !ok {
		return errors.New("jose: a key set must be an object")
	}
	items, ok := obj["keys"].AsArray()
	if !ok {
		return errors.New("jose: a key set needs a keys array")
	}
	keys := make([]JWK, len(items))
	for i, item := range items {
		if err := keys[i].fromValue(item); err != nil {
			return fmt.Errorf("jose: key %d: %w", i, err)
		}
	}
	s.Keys = keys
	return nil
}

// UnmarshalJSON reads one key.
func (k *JWK) UnmarshalJSON(data []byte) error {
	v, err := jsonx.Parse(data)
	if err != nil {
		return err
	}
	return k.fromValue(v)
}

func (k *JWK) fromValue(v jsonx.Value) error {
	obj, ok := v.AsObject()
	if !ok {
		return errors.New("a key must be an object")
	}
	kty, ok := obj["kty"].AsString()
	if !ok {
		return errors.New("a key needs kty, a string")
	}
	out := JWK{Kty: kty}
	for name, field := range map[string]**string{
		"kid": &out.Kid, "alg": &out.Alg, "use": &out.Use, "crv": &out.Crv,
		"x": &out.X, "y": &out.Y, "n": &out.N, "e": &out.E,
	} {
		s, err := optString(obj, name)
		if err != nil {
			return err
		}
		*field = s
	}
	*k = out
	return nil
}

// UnmarshalJSON reads a JWS header.
func (h *Header) UnmarshalJSON(data []byte) error {
	parsed, err := parseHeader(data)
	if err != nil {
		return err
	}
	*h = parsed
	return nil
}

func parseHeader(data []byte) (Header, error) {
	v, err := jsonx.Parse(data)
	if err != nil {
		return Header{}, err
	}
	obj, ok := v.AsObject()
	if !ok {
		return Header{}, errors.New("jose: a header must be an object")
	}
	alg, ok := obj["alg"].AsString()
	if !ok {
		return Header{}, errors.New("jose: a header needs alg, a string")
	}
	kid, err := optString(obj, "kid")
	if err != nil {
		return Header{}, err
	}
	h := Header{Alg: alg, Kid: kid}
	if typ, ok := obj["typ"].AsString(); ok {
		h.Typ = &typ
	}
	return h, nil
}

// optString reads a member serde held as Option<String>: missing or null is nil, a string is
// itself, anything else is an error.
func optString(obj map[string]jsonx.Value, name string) (*string, error) {
	v, present := obj[name]
	if !present || v.IsNull() {
		return nil, nil
	}
	s, ok := v.AsString()
	if !ok {
		return nil, fmt.Errorf("%s must be a string", name)
	}
	return &s, nil
}
