package push

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/hex"
	"testing"
)

// TestEncryptRFC8291Section5Vector validates our aes128gcm implementation against
// the official RFC 8291 Section 5 test vector ("When I grow up, I want to be a watermelon").
func TestEncryptRFC8291Section5Vector(t *testing.T) {
	uaPubBytes, err := base64.RawURLEncoding.DecodeString("BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4")
	if err != nil {
		t.Fatalf("decode ua_public: %v", err)
	}
	asPrivBytes, err := base64.RawURLEncoding.DecodeString("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw")
	if err != nil {
		t.Fatalf("decode as_private: %v", err)
	}
	authSecret, err := base64.RawURLEncoding.DecodeString("BTBZMqHH6r4Tts7J_aSIgg")
	if err != nil {
		t.Fatalf("decode auth_secret: %v", err)
	}
	salt, err := base64.RawURLEncoding.DecodeString("DGv6ra1nlYgDCS1FRnbzlw")
	if err != nil {
		t.Fatalf("decode salt: %v", err)
	}

	uaKey, err := ecdh.P256().NewPublicKey(uaPubBytes)
	if err != nil {
		t.Fatalf("parse ua_public: %v", err)
	}
	asPriv, err := ecdh.P256().NewPrivateKey(asPrivBytes)
	if err != nil {
		t.Fatalf("parse as_private: %v", err)
	}

	plaintext := []byte("When I grow up, I want to be a watermelon")
	got, err := encryptWebPushWithParams(plaintext, uaKey, authSecret, salt, asPriv, 4096)
	if err != nil {
		t.Fatalf("encryptWebPushWithParams: %v", err)
	}

	// RFC 8291 Section 5 expected ciphertext body (86-byte header + 42-byte plaintext+0x02 + 16-byte tag = 144 bytes).
	wantHex := "0c6bfaadad67958803092d454676f397" +
		"00001000" +
		"41" +
		"04fe33f4ab0dea71914db55823f73b54948f41306d920732dbb9a59a53286482200e597a7b7bc260ba1c227998580992e93973002f3012a28ae8f06bbb78e5ec0f" +
		"f297de5b429bba7153d3a4ae0caa091fd425f3b4b5414add8ab37a19c1bbb05cf5cb5b2a2e0562d558635641ec52812c6c8ff42e95ccb86be7cd"
	want, err := hex.DecodeString(wantHex)
	if err != nil {
		t.Fatalf("decode expected hex: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("RFC 8291 Section 5 vector mismatch:\n got: %x\nwant: %x", got, want)
	}
}
