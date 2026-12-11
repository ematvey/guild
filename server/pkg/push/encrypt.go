package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	webPushRecordSize uint32 = 4096
	aesGCMTagSize            = 16
	saltSize                 = 16
	authSecretSize           = 16
	p256PublicKeySize        = 65
)

// EncryptPayload encrypts plaintext for a Web Push subscription according to
// RFC 8291 (Message Encryption for Web Push) and RFC 8188 (aes128gcm).
func EncryptPayload(plaintext []byte, p256dhB64, authB64 string) ([]byte, error) {
	uaPubBytes, err := decodeBase64Key(p256dhB64)
	if err != nil || len(uaPubBytes) != p256PublicKeySize || uaPubBytes[0] != 0x04 {
		return nil, errors.New("invalid push p256dh public key")
	}
	uaKey, err := ecdh.P256().NewPublicKey(uaPubBytes)
	if err != nil {
		return nil, fmt.Errorf("invalid push p256dh public key: %w", err)
	}

	authSecret, err := decodeBase64Key(authB64)
	if err != nil || len(authSecret) != authSecretSize {
		return nil, errors.New("invalid push auth secret")
	}

	asPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ephemeral p256 key: %w", err)
	}
	salt := make([]byte, saltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, fmt.Errorf("generate push salt: %w", err)
	}

	return encryptWebPushWithParams(plaintext, uaKey, authSecret, salt, asPriv, webPushRecordSize)
}

func encryptWebPushWithParams(
	plaintext []byte,
	uaKey *ecdh.PublicKey,
	authSecret []byte,
	salt []byte,
	asPriv *ecdh.PrivateKey,
	rs uint32,
) ([]byte, error) {
	if len(salt) != saltSize {
		return nil, errors.New("salt must be 16 bytes")
	}
	if len(authSecret) != authSecretSize {
		return nil, errors.New("auth secret must be 16 bytes")
	}

	ecdhSecret, err := asPriv.ECDH(uaKey)
	if err != nil {
		return nil, fmt.Errorf("compute ecdh shared secret: %w", err)
	}

	uaPubBytes := uaKey.Bytes()
	asPubBytes := asPriv.PublicKey().Bytes()

	// RFC 8291 Section 3.3:
	//   PRK_key = HMAC-SHA-256(auth_secret, ecdh_secret)
	//   key_info = "WebPush: info\x00" || ua_public || as_public
	//   IKM = HKDF-Expand(PRK_key, key_info, 32)
	prkKey := hkdfExtract(authSecret, ecdhSecret)
	keyInfo := make([]byte, 0, len("WebPush: info\x00")+len(uaPubBytes)+len(asPubBytes))
	keyInfo = append(keyInfo, "WebPush: info\x00"...)
	keyInfo = append(keyInfo, uaPubBytes...)
	keyInfo = append(keyInfo, asPubBytes...)
	ikm := hkdfExpand(prkKey, keyInfo, 32)

	// RFC 8291 Section 3.4 & RFC 8188 Section 2.2-2.3:
	//   PRK = HMAC-SHA-256(salt, IKM)
	//   CEK = HKDF-Expand(PRK, "Content-Encoding: aes128gcm\x00", 16)
	//   NONCE = HKDF-Expand(PRK, "Content-Encoding: nonce\x00", 12)
	prk := hkdfExtract(salt, ikm)
	cek := hkdfExpand(prk, []byte("Content-Encoding: aes128gcm\x00"), 16)
	nonce := hkdfExpand(prk, []byte("Content-Encoding: nonce\x00"), 12)

	// RFC 8188 Section 2: single final record terminated with 0x02 delimiter.
	const maxPushPlaintextBytes = 1 << 20
	if len(plaintext) > maxPushPlaintextBytes {
		return nil, fmt.Errorf("plaintext length %d exceeds maximum %d bytes", len(plaintext), maxPushPlaintextBytes)
	}
	padded := make([]byte, len(plaintext)+1)
	copy(padded, plaintext)
	padded[len(plaintext)] = 0x02

	if minRS := uint32(len(padded) + aesGCMTagSize); minRS > rs {
		rs = minRS
	}

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, fmt.Errorf("create aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create aes-gcm: %w", err)
	}
	ciphertext := gcm.Seal(nil, nonce, padded, nil)

	// RFC 8188 header: salt[16] || rs[4] || idlen[1]=65 || as_public[65]
	out := make([]byte, 0, saltSize+4+1+len(asPubBytes)+len(ciphertext))
	out = append(out, salt...)
	var rsBuf [4]byte
	binary.BigEndian.PutUint32(rsBuf[:], rs)
	out = append(out, rsBuf[:]...)
	out = append(out, byte(len(asPubBytes)))
	out = append(out, asPubBytes...)
	out = append(out, ciphertext...)
	return out, nil
}

func hkdfExtract(salt, ikm []byte) []byte {
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	return mac.Sum(nil)
}

func hkdfExpand(prk, info []byte, length int) []byte {
	out := make([]byte, 0, length)
	var prev []byte
	for counter := byte(1); len(out) < length; counter++ {
		mac := hmac.New(sha256.New, prk)
		mac.Write(prev)
		mac.Write(info)
		mac.Write([]byte{counter})
		prev = mac.Sum(nil)
		out = append(out, prev...)
	}
	return out[:length]
}

func decodeBase64Key(s string) ([]byte, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(s), "=")
	if trimmed == "" {
		return nil, errors.New("empty key")
	}
	if strings.ContainsAny(trimmed, "+/") {
		return base64.RawStdEncoding.DecodeString(trimmed)
	}
	return base64.RawURLEncoding.DecodeString(trimmed)
}
