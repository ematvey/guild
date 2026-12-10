package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	MasterKeyLen = 32
	AESNonceLen  = 12
	AESTagLen    = 16
)

// MasterKeyBytes decodes a 64-char hex string into a 32-byte AES-256 master key.
func MasterKeyBytes(masterKeyHex string) ([]byte, error) {
	key, err := hex.DecodeString(masterKeyHex)
	if err != nil || len(key) != MasterKeyLen {
		return nil, errors.New("master key must decode to 32 bytes")
	}
	return key, nil
}

// EncryptSecret encrypts plaintext using AES-256-GCM with a random 12-byte nonce,
// encoded as lowercase hex(nonce || ciphertext || tag).
func EncryptSecret(masterKey []byte, plaintext string) (string, error) {
	if len(masterKey) != MasterKeyLen {
		return "", errors.New("master key must be 32 bytes")
	}
	nonce := make([]byte, AESNonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	return encryptSecretWithNonce(masterKey, nonce, plaintext)
}

func encryptSecretWithNonce(masterKey, nonce []byte, plaintext string) (string, error) {
	block, err := aes.NewCipher(masterKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	out := gcm.Seal(append([]byte(nil), nonce...), nonce, []byte(plaintext), nil)
	return hex.EncodeToString(out), nil
}

// DecryptSecret decodes hex(nonce || ciphertext || tag) and decrypts using AES-256-GCM.
func DecryptSecret(masterKey []byte, encoded string) (string, error) {
	if len(masterKey) != MasterKeyLen {
		return "", errors.New("master key must be 32 bytes")
	}
	raw, err := hex.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("decode hex ciphertext: %w", err)
	}
	if len(raw) < AESNonceLen+AESTagLen {
		return "", errors.New("ciphertext too short")
	}
	block, err := aes.NewCipher(masterKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := raw[:AESNonceLen]
	ciphertext := raw[AESNonceLen:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("decrypt secret: %w", err)
	}
	return string(plaintext), nil
}

// SHA256Hex returns the lowercase hex SHA-256 digest of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// SHA256HexString returns the lowercase hex SHA-256 digest of s.
func SHA256HexString(s string) string {
	return SHA256Hex([]byte(s))
}

// RandomHex generates n random bytes encoded as lowercase hex.
func RandomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// RandomToken generates 32 random bytes encoded as 64 lowercase hex characters.
func RandomToken() (string, error) {
	return RandomHex(32)
}

// Base64URLEncode encodes bytes using unpadded base64url (RFC 4648 §5).
func Base64URLEncode(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}

// Base64URLDecode decodes unpadded (or padded) base64url strings.
func Base64URLDecode(s string) ([]byte, error) {
	s = strings.TrimRight(s, "=")
	return base64.RawURLEncoding.DecodeString(s)
}

// HMACSHA256 computes HMAC-SHA256 over one or more slices.
func HMACSHA256(key []byte, parts ...[]byte) []byte {
	mac := hmac.New(sha256.New, key)
	for _, p := range parts {
		_, _ = mac.Write(p)
	}
	return mac.Sum(nil)
}

// ConstantTimeEqual compares two strings in constant time.
func ConstantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

// SignHS256JWT signs claims as a compact HS256 JWT.
func SignHS256JWT(secret string, claims any) (string, error) {
	hdrBytes, err := json.Marshal(jwtHeader{Alg: "HS256", Typ: "JWT"})
	if err != nil {
		return "", err
	}
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := Base64URLEncode(hdrBytes) + "." + Base64URLEncode(payloadBytes)
	sig := HMACSHA256([]byte(secret), []byte(signingInput))
	return signingInput + "." + Base64URLEncode(sig), nil
}

// VerifyHS256JWT verifies an HS256 JWT signature and decodes its payload into out.
// If the token contains a numeric "exp" claim, expiration is validated with leeway.
func VerifyHS256JWT(secret, token string, leeway time.Duration, out any) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return errors.New("invalid jwt format")
	}
	hdrRaw, err := Base64URLDecode(parts[0])
	if err != nil {
		return errors.New("invalid jwt header encoding")
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrRaw, &hdr); err != nil || hdr.Alg != "HS256" {
		return errors.New("invalid jwt algorithm")
	}
	expected := HMACSHA256([]byte(secret), []byte(parts[0]+"."+parts[1]))
	got, err := Base64URLDecode(parts[2])
	if err != nil || len(got) != len(expected) || subtle.ConstantTimeCompare(got, expected) != 1 {
		return errors.New("invalid jwt signature")
	}
	payloadRaw, err := Base64URLDecode(parts[1])
	if err != nil {
		return errors.New("invalid jwt payload encoding")
	}
	var expCheck struct {
		Exp *float64 `json:"exp"`
	}
	if err := json.Unmarshal(payloadRaw, &expCheck); err != nil {
		return errors.New("invalid jwt payload")
	}
	if expCheck.Exp != nil {
		now := float64(time.Now().UnixNano()) / 1e9
		if now > *expCheck.Exp+leeway.Seconds() {
			return errors.New("jwt expired")
		}
	}
	if out != nil {
		if err := json.Unmarshal(payloadRaw, out); err != nil {
			return fmt.Errorf("decode jwt claims: %w", err)
		}
	}
	return nil
}

// UUIDv7 generates a time-ordered UUIDv7 string.
func UUIDv7() string {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString()
	}
	return id.String()
}

// UUIDv5 generates a deterministic SHA-1 namespace UUIDv5 string.
func UUIDv5(namespace uuid.UUID, name string) string {
	return uuid.NewSHA1(namespace, []byte(name)).String()
}

// IsUUID reports whether s parses as a canonical UUID.
func IsUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	_, err := uuid.Parse(s)
	return err == nil
}
