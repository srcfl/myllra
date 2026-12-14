package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
)

const (
	// recordSize is the one record a push message is (RFC 8291, section 4).
	recordSize = 4096
	// overhead is what comes on top of the text: the header with the sender's public key, the byte
	// that ends the record, and the tag.
	overhead = 16 + 4 + 1 + 65 + 1 + 16
	// MaxPayload is the longest text that fits in the 4096 bytes every push service takes.
	MaxPayload = recordSize - overhead
)

// encrypt seals plain for the browser of s, as RFC 8291 and RFC 8188 (aes128gcm) say. Only that
// browser can read it: the push service that carries it has neither key.
func encrypt(s *Subscription, plain []byte) ([]byte, error) {
	sender, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return encryptWith(s, plain, sender, salt)
}

func encryptWith(s *Subscription, plain []byte, sender *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(plain) > MaxPayload {
		return nil, errors.New("push: the note is too long")
	}
	browser, auth, err := s.secrets()
	if err != nil {
		return nil, err
	}
	shared, err := sender.ECDH(browser)
	if err != nil {
		return nil, err
	}
	from := sender.PublicKey().Bytes()
	info := append(append([]byte("WebPush: info\x00"), browser.Bytes()...), from...)
	ikm, err := hkdf.Key(sha256.New, shared, auth, string(info), 32)
	if err != nil {
		return nil, err
	}
	key, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(plain)+overhead)
	out = append(out, salt...)
	out = binary.BigEndian.AppendUint32(out, recordSize)
	out = append(out, byte(len(from)))
	out = append(out, from...)
	// 0x02 marks the last record; there is no padding after it.
	return aead.Seal(out, nonce, append(append(make([]byte, 0, len(plain)+1), plain...), 2), nil), nil
}
