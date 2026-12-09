package jose

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"
)

var b64 = base64.RawURLEncoding

func ptr[T any](v T) *T { return &v }

// signJWT is the Rust tests' sign_jwt: header and payload as compact JSON, base64url, signed.
func signJWT(t *testing.T, header, payload any, sign func([]byte) []byte) string {
	t.Helper()
	h, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	p, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return signSegments(b64.EncodeToString(h), b64.EncodeToString(p), sign)
}

func signSegments(h, p string, sign func([]byte) []byte) string {
	input := h + "." + p
	return input + "." + b64.EncodeToString(sign([]byte(input)))
}

func sha(hash crypto.Hash, msg []byte) []byte {
	h := hash.New()
	h.Write(msg)
	return h.Sum(nil)
}

type ecKey struct {
	priv *ecdsa.PrivateKey
	size int
	hash crypto.Hash
}

func newECKey(t *testing.T, curve elliptic.Curve, size int, hash crypto.Hash) ecKey {
	t.Helper()
	priv, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return ecKey{priv: priv, size: size, hash: hash}
}

// sign is a fixed-size r || s signature, as JWS wants it.
func (k ecKey) sign(msg []byte) []byte {
	r, s, err := ecdsa.Sign(rand.Reader, k.priv, sha(k.hash, msg))
	if err != nil {
		panic(err)
	}
	out := make([]byte, 2*k.size)
	r.FillBytes(out[:k.size])
	s.FillBytes(out[k.size:])
	return out
}

func (k ecKey) jwk(kid, crv, alg string) JWK {
	point, err := k.priv.PublicKey.Bytes()
	if err != nil {
		panic(err)
	}
	return JWK{
		Kid: ptr(kid), Kty: "EC", Use: ptr("sig"), Alg: ptr(alg), Crv: ptr(crv),
		X: ptr(b64.EncodeToString(point[1 : 1+k.size])),
		Y: ptr(b64.EncodeToString(point[1+k.size:])),
	}
}

func rsaJWK(kid string, pub *rsa.PublicKey) JWK {
	return JWK{
		Kid: ptr(kid), Kty: "RSA",
		N: ptr(b64.EncodeToString(pub.N.Bytes())),
		E: ptr(b64.EncodeToString(big.NewInt(int64(pub.E)).Bytes())),
	}
}

// es256_jwk_verifies_and_rejects_tampered
func TestES256JWKVerifiesAndRejectsTampered(t *testing.T) {
	key := newECKey(t, elliptic.P256(), 32, crypto.SHA256)
	jwk := key.jwk("k1", "P-256", "ES256")
	token := signJWT(t, map[string]any{"alg": "ES256", "kid": "k1"}, map[string]any{
		"iss": "https://auth.example.com", "aud": "https://myllra.example.com/mcp",
		"email": "fredrik@example.com", "email_verified": true, "scope": "openid myllra:read",
	}, key.sign)
	parts := strings.Split(token, ".")
	input := parts[0] + "." + parts[1]
	sig, err := b64.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	header := Header{Alg: "ES256", Kid: ptr("k1")}
	if !verifyWithKeys([]JWK{jwk}, header, []byte(input), sig) {
		t.Fatal("a good ES256 signature did not verify")
	}
	if verifyWithKeys([]JWK{jwk}, header, []byte("tampered.input"), sig) {
		t.Fatal("a signature verified over other input")
	}
	payload, err := Verify(token, []JWK{jwk})
	if err != nil {
		t.Fatal(err)
	}
	if email, _ := payload.Get("email").AsString(); email != "fredrik@example.com" {
		t.Fatalf("payload email = %q", email)
	}
}

// eddsa_jwk_verifies
func TestEdDSAJWKVerifies(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwk := JWK{Kid: ptr("ed1"), Kty: "OKP", Use: ptr("sig"), Alg: ptr("EdDSA"), Crv: ptr("Ed25519"),
		X: ptr(b64.EncodeToString(pub))}
	sig := ed25519.Sign(priv, []byte("hello.world"))
	if !verifyWithJWK(&jwk, "EdDSA", []byte("hello.world"), sig) {
		t.Fatal("a good Ed25519 signature did not verify")
	}
	if verifyWithJWK(&jwk, "EdDSA", []byte("hello.world!"), sig) {
		t.Fatal("an Ed25519 signature verified over other input")
	}
	short := jwk
	short.X = ptr(b64.EncodeToString(pub[:31]))
	if verifyWithJWK(&short, "EdDSA", []byte("hello.world"), sig) {
		t.Fatal("a 31-byte Ed25519 key verified")
	}
}

func TestEveryAlgorithmVerifies(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p256 := newECKey(t, elliptic.P256(), 32, crypto.SHA256)
	p384 := newECKey(t, elliptic.P384(), 48, crypto.SHA384)
	edPub, edPriv, _ := ed25519.GenerateKey(rand.Reader)
	keys := []JWK{
		p256.jwk("p256", "P-256", "ES256"),
		p384.jwk("p384", "P-384", "ES384"),
		{Kid: ptr("ed"), Kty: "OKP", Crv: ptr("Ed25519"), X: ptr(b64.EncodeToString(edPub))},
		rsaJWK("rsa", &rsaKey.PublicKey),
	}
	pkcs1 := func(hash crypto.Hash) func([]byte) []byte {
		return func(msg []byte) []byte {
			sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, hash, sha(hash, msg))
			if err != nil {
				panic(err)
			}
			return sig
		}
	}
	pss := func(hash crypto.Hash) func([]byte) []byte {
		return func(msg []byte) []byte {
			sig, err := rsa.SignPSS(rand.Reader, rsaKey, hash, sha(hash, msg), &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
			if err != nil {
				panic(err)
			}
			return sig
		}
	}
	cases := []struct {
		alg, kid string
		sign     func([]byte) []byte
	}{
		{"ES256", "p256", p256.sign},
		{"ES384", "p384", p384.sign},
		{"EdDSA", "ed", func(msg []byte) []byte { return ed25519.Sign(edPriv, msg) }},
		{"RS256", "rsa", pkcs1(crypto.SHA256)},
		{"RS384", "rsa", pkcs1(crypto.SHA384)},
		{"PS256", "rsa", pss(crypto.SHA256)},
		{"PS384", "rsa", pss(crypto.SHA384)},
	}
	for _, c := range cases {
		t.Run(c.alg, func(t *testing.T) {
			token := signJWT(t, map[string]any{"alg": c.alg, "kid": c.kid}, map[string]any{"sub": "x"}, c.sign)
			if _, err := Verify(token, keys); err != nil {
				t.Fatalf("%s with its key: %v", c.alg, err)
			}
			// With no kid every key is tried.
			noKid := signJWT(t, map[string]any{"alg": c.alg}, map[string]any{"sub": "x"}, c.sign)
			if _, err := Verify(noKid, keys); err != nil {
				t.Fatalf("%s with no kid: %v", c.alg, err)
			}
			// A kid that names another key finds none.
			other := signJWT(t, map[string]any{"alg": c.alg, "kid": "nope"}, map[string]any{"sub": "x"}, c.sign)
			if _, err := Verify(other, keys); !IsSignatureMiss(err) {
				t.Fatalf("%s with an unknown kid: %v", c.alg, err)
			}
		})
	}
	// PSS with the wrong salt length is refused, as aws-lc's fixed salt does.
	sig, err := rsa.SignPSS(rand.Reader, rsaKey, crypto.SHA256, sha(crypto.SHA256, []byte("m")), &rsa.PSSOptions{SaltLength: 20})
	if err != nil {
		t.Fatal(err)
	}
	if verifyWithJWK(&keys[3], "PS256", []byte("m"), sig) {
		t.Fatal("a PSS signature with a 20-byte salt verified")
	}
}

func TestKeyChoice(t *testing.T) {
	key := newECKey(t, elliptic.P256(), 32, crypto.SHA256)
	msg := []byte("a.b")
	sig := key.sign(msg)
	good := key.jwk("k1", "P-256", "ES256")
	header := Header{Alg: "ES256", Kid: ptr("k1")}

	noKid := good
	noKid.Kid = nil
	encUse := good
	encUse.Use = ptr("enc")
	noUse := good
	noUse.Use = nil
	otherAlg := good
	otherAlg.Alg = ptr("ES384")
	noAlg := good
	noAlg.Alg = nil
	wrongCrv := good
	wrongCrv.Crv = ptr("P-384")
	asRSA := good
	asRSA.Kty = "RSA"
	cases := []struct {
		name   string
		jwk    JWK
		header Header
		want   bool
	}{
		{"the key", good, header, true},
		{"a header kid and a key with none", noKid, header, false},
		{"no header kid and a key with none", noKid, Header{Alg: "ES256"}, true},
		{"a key for encryption", encUse, header, false},
		{"a key with no use", noUse, header, true},
		{"a key for another alg", otherAlg, header, false},
		{"a key with no alg", noAlg, header, true},
		{"a key on another curve", wrongCrv, header, false},
		{"a key of another kty", asRSA, header, false},
	}
	for _, c := range cases {
		if got := verifyWithKeys([]JWK{c.jwk}, c.header, msg, sig); got != c.want {
			t.Errorf("%s: verified %v, want %v", c.name, got, c.want)
		}
	}
	// A bad key before the good one does not stop the search.
	if !verifyWithKeys([]JWK{encUse, wrongCrv, good}, header, msg, sig) {
		t.Error("the good key after two bad ones did not verify")
	}
}

func TestKeysThatAWSLCRefuses(t *testing.T) {
	key := newECKey(t, elliptic.P256(), 32, crypto.SHA256)
	msg := []byte("a.b")
	sig := key.sign(msg)
	good := key.jwk("k1", "P-256", "ES256")

	// x and y of 33 bytes with a leading zero: aws-lc wants exactly 32.
	x, _ := b64.DecodeString(*good.X)
	long := good
	long.X = ptr(b64.EncodeToString(append([]byte{0}, x...)))
	if verifyWithJWK(&long, "ES256", msg, sig) {
		t.Error("a 33-byte x verified")
	}
	// A point that is not on the curve.
	off := good
	off.Y = ptr(b64.EncodeToString(make([]byte, 32)))
	if verifyWithJWK(&off, "ES256", msg, sig) {
		t.Error("a point off the curve verified")
	}
	// An ASN.1 signature is not the fixed form.
	asn1, _ := ecdsa.SignASN1(rand.Reader, key.priv, sha(crypto.SHA256, msg))
	if verifyWithJWK(&good, "ES256", msg, asn1) {
		t.Error("an ASN.1 signature verified")
	}

	// An RSA modulus under 2048 bits.
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	smallSig, _ := rsa.SignPKCS1v15(rand.Reader, small, crypto.SHA256, sha(crypto.SHA256, msg))
	smallJWK := rsaJWK("s", &small.PublicKey)
	if verifyWithJWK(&smallJWK, "RS256", msg, smallSig) {
		t.Error("a 1024-bit RSA key verified")
	}
	// Leading zeros of n and e are not counted.
	big2048, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	padded := rsaJWK("p", &big2048.PublicKey)
	padded.N = ptr(b64.EncodeToString(append([]byte{0, 0}, big2048.N.Bytes()...)))
	padded.E = ptr(b64.EncodeToString([]byte{0, 1, 0, 1}))
	bigSig, _ := rsa.SignPKCS1v15(rand.Reader, big2048, crypto.SHA256, sha(crypto.SHA256, msg))
	if !verifyWithJWK(&padded, "RS256", msg, bigSig) {
		t.Error("an RSA key with leading zeros did not verify")
	}
	// RS512 is not supported, so a token with it never reaches a key.
	if verifyWithJWK(&padded, "RS512", msg, bigSig) {
		t.Error("RS512 verified")
	}
}

// claims_validation_checks_issuer_audience_expiry_and_lifetime (its last two lines)
func TestUnsupportedAlgs(t *testing.T) {
	for _, alg := range []string{"none", "HS256", "HS384", "RS512", "PS512", "ES512", "es256", ""} {
		if IsSupportedAlg(alg) {
			t.Errorf("%q is supported", alg)
		}
	}
	for _, alg := range []string{"ES256", "ES384", "EdDSA", "RS256", "RS384", "PS256", "PS384"} {
		if !IsSupportedAlg(alg) {
			t.Errorf("%q is not supported", alg)
		}
	}
}

// Each way a token can be wrong has the Rust build's text, in the Rust build's order.
func TestVerifyReasons(t *testing.T) {
	key := newECKey(t, elliptic.P256(), 32, crypto.SHA256)
	keys := []JWK{key.jwk("k1", "P-256", "ES256")}
	header := b64.EncodeToString([]byte(`{"alg":"ES256","kid":"k1"}`))
	payload := b64.EncodeToString([]byte(`{"sub":"x"}`))
	good := signSegments(header, payload, key.sign)
	goodSig := good[strings.LastIndex(good, ".")+1:]
	enc := func(s string) string { return b64.EncodeToString([]byte(s)) }

	cases := []struct {
		name, token, want string
		miss              bool
	}{
		{"two parts", header + "." + payload, reasonMalformed, false},
		{"four parts", good + ".x", reasonMalformed, false},
		{"empty", "", reasonMalformed, false},
		{"padded header", header + "=." + payload + "." + goodSig, reasonHeaderEncoding, false},
		{"standard base64 header", "a+b/." + payload + "." + goodSig, reasonHeaderEncoding, false},
		{"header with stray bits", "QR." + payload + "." + goodSig, reasonHeaderEncoding, false},
		{"header that is not JSON", enc("nope") + "." + payload + "." + goodSig, reasonHeaderJSON, false},
		{"header with no alg", enc(`{"kid":"k1"}`) + "." + payload + "." + goodSig, reasonHeaderJSON, false},
		{"header with a numeric alg", enc(`{"alg":256}`) + "." + payload + "." + goodSig, reasonHeaderJSON, false},
		{"header with a numeric kid", enc(`{"alg":"ES256","kid":1}`) + "." + payload + "." + goodSig, reasonHeaderJSON, false},
		{"header that is an array", enc(`["ES256"]`) + "." + payload + "." + goodSig, reasonHeaderJSON, false},
		{"alg none", enc(`{"alg":"none"}`) + "." + payload + ".", reasonAlg, false},
		{"alg HS256", enc(`{"alg":"HS256"}`) + "." + payload + "." + goodSig, reasonAlg, false},
		{"signature that is not base64", header + "." + payload + ".!!", reasonSignatureEncoded, false},
		{"signature of another payload", header + "." + enc(`{"sub":"y"}`) + "." + goodSig, reasonSignatureMiss, true},
		{"payload that is not base64", signSegments(header, "!!", key.sign), reasonPayloadEncoding, false},
		{"payload that is not JSON", signSegments(header, enc("nope"), key.sign), reasonPayloadJSON, false},
	}
	for _, c := range cases {
		_, err := Verify(c.token, keys)
		ve, ok := err.(*VerifyError)
		if !ok {
			t.Errorf("%s: error %v, want a VerifyError", c.name, err)
			continue
		}
		if ve.Reason != c.want || IsSignatureMiss(err) != c.miss {
			t.Errorf("%s: %q (miss %v), want %q (miss %v)", c.name, ve.Reason, IsSignatureMiss(err), c.want, c.miss)
		}
	}

	// A header with a typ of any type, and members Rust did not read, is fine.
	odd := signSegments(enc(`{"alg":"ES256","kid":"k1","typ":7,"x5t":["a"]}`), payload, key.sign)
	if _, err := Verify(odd, keys); err != nil {
		t.Errorf("a header with an odd typ: %v", err)
	}
	// Any JSON payload verifies; whether it is an object is the claims' business.
	array := signSegments(header, enc(`[1,2]`), key.sign)
	if v, err := Verify(array, keys); err != nil {
		t.Errorf("an array payload: %v", err)
	} else if _, ok := v.AsArray(); !ok {
		t.Errorf("an array payload came back as %s", v)
	}
}

// A token longer than MaxTokenBytes is refused before any part of it is decoded; one at the
// limit still verifies. Below it, a header or payload nested deeper than JSON may be is
// refused as JSON that does not read, without the stack its depth would take.
func TestVerifyRefusesLongAndDeepTokens(t *testing.T) {
	key := newECKey(t, elliptic.P256(), 32, crypto.SHA256)
	keys := []JWK{key.jwk("k1", "P-256", "ES256")}
	header := b64.EncodeToString([]byte(`{"alg":"ES256","kid":"k1"}`))
	enc := func(s string) string { return b64.EncodeToString([]byte(s)) }

	// The payload's pad fills the token up to the limit: the signature is 86 characters.
	room := MaxTokenBytes - len(header) - 1 - 1 - 86
	pad := strings.Repeat("p", room*3/4-len(`{"pad":""}`))
	atLimit := signSegments(header, enc(`{"pad":"`+pad+`"}`), key.sign)
	if len(atLimit) > MaxTokenBytes || len(atLimit) < MaxTokenBytes-3 {
		t.Fatalf("the token at the limit is %d bytes", len(atLimit))
	}
	if v, err := Verify(atLimit, keys); err != nil {
		t.Fatalf("a token of %d bytes: %v", len(atLimit), err)
	} else if got, _ := v.Get("pad").AsString(); got != pad {
		t.Fatal("the pad did not come back")
	}

	deep := strings.Repeat("[", 10_000)
	for _, c := range []struct{ name, token, want string }{
		{"a few bytes over", signSegments(header, enc(`{"pad":"`+pad+strings.Repeat("p", 4)+`"}`), key.sign), reasonTooLong},
		{"a header of a million [", enc(strings.Repeat("[", 1<<20)) + ".x.x", reasonTooLong},
		{"no dots at all", strings.Repeat("a", MaxTokenBytes+1), reasonTooLong},
		{"a header of 10,000 [", enc(deep) + "." + enc(`{}`) + ".x", reasonHeaderJSON},
		{"a payload of 10,000 [", signSegments(header, enc(deep), key.sign), reasonPayloadJSON},
	} {
		_, err := Verify(c.token, keys)
		var ve *VerifyError
		if !errors.As(err, &ve) || ve.Reason != c.want || IsSignatureMiss(err) {
			t.Errorf("%s (%d bytes): %v, want %q", c.name, len(c.token), err, c.want)
		}
	}
}

func TestDecodeSegment(t *testing.T) {
	for _, bad := range []string{"QQ==", "QQ=", "QR", "Q\nQ", "Q\rQ", "Q", "a+b/", "!"} {
		if _, err := decodeSegment(bad); err == nil {
			t.Errorf("%q decoded", bad)
		}
	}
	for in, want := range map[string]string{"": "", "QQ": "A", "QUI": "AB", "_-8": "\xff\xef"} {
		got, err := decodeSegment(in)
		if err != nil || string(got) != want {
			t.Errorf("%q: %q, %v; want %q", in, got, err, want)
		}
	}
}

// A key set reads as serde read the Rust Jwks: exact names, unknown members skipped, kty a
// string, other members a string or null.
func TestKeySetReading(t *testing.T) {
	var set JWKS
	err := json.Unmarshal([]byte(`{"keys":[
		{"kty":"EC","kid":"a","use":"sig","alg":"ES256","crv":"P-256","x":"AA","y":"AQ","x5c":["MII"],"Kid":"shouting"},
		{"kty":"RSA","kid":null,"n":"AQAB","e":"AQAB"}
	],"extra":true}`), &set)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Keys) != 2 {
		t.Fatalf("%d keys", len(set.Keys))
	}
	k := set.Keys[0]
	if k.Kty != "EC" || *k.Kid != "a" || *k.Use != "sig" || *k.Alg != "ES256" || *k.Crv != "P-256" || *k.X != "AA" || *k.Y != "AQ" || k.N != nil || k.E != nil {
		t.Errorf("first key %+v", k)
	}
	if set.Keys[1].Kid != nil {
		t.Errorf("a null kid read as %q", *set.Keys[1].Kid)
	}

	var empty JWKS
	if err := json.Unmarshal([]byte(`{"keys":[]}`), &empty); err != nil || empty.Keys == nil || len(empty.Keys) != 0 {
		t.Errorf("an empty set: %v, %#v", err, empty.Keys)
	}

	for _, bad := range []string{
		`{}`, `{"keys":null}`, `{"keys":{}}`, `{"Keys":[]}`, `[]`, `null`,
		`{"keys":[{}]}`, `{"keys":[{"kty":null}]}`, `{"keys":[{"kty":1}]}`,
		`{"keys":[{"kty":"EC","kid":7}]}`, `{"keys":[{"kty":"EC","x":true}]}`,
		`{"keys":[{"kty":"EC","use":["sig"]}]}`, `{"keys":[1]}`,
		`{"keys":[]} x`,
	} {
		var s JWKS
		if err := s.UnmarshalJSON([]byte(bad)); err == nil {
			t.Errorf("%s read as a key set", bad)
		}
	}
}
