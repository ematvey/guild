// Package connectorrelease defines the signed, platform-specific Guild runner release.
package connectorrelease

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
)

type Manifest struct {
	Platform  string `json:"platform"`
	Version   string `json:"version"`
	Size      int64  `json:"size"`
	Digest    string `json:"sha256"`
	Signature []byte `json:"signature"`
}

func Sequence(v string) uint64 {
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil || strconv.FormatUint(n, 10) != v {
		return 0
	}
	return n
}

func (m Manifest) message() []byte {
	return []byte(fmt.Sprintf("guild-runner-v1\n%s\n%s\n%d\n%s\n", m.Platform, m.Version, m.Size, m.Digest))
}

func Sign(platform, version string, artifact io.Reader, key ed25519.PrivateKey) (Manifest, error) {
	hash := sha256.New()
	size, err := io.Copy(hash, artifact)
	if err != nil {
		return Manifest{}, err
	}
	if Sequence(version) == 0 || size == 0 {
		return Manifest{}, errors.New("positive decimal version and nonempty artifact required")
	}
	m := Manifest{Platform: platform, Version: version, Size: size, Digest: hex.EncodeToString(hash.Sum(nil))}
	m.Signature = ed25519.Sign(key, m.message())
	return m, nil
}

func (m Manifest) Verify(platform, publicKey string) error {
	key, err := base64.StdEncoding.DecodeString(publicKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return errors.New("invalid connector public key")
	}
	digest, err := hex.DecodeString(m.Digest)
	if m.Platform != platform || Sequence(m.Version) == 0 || m.Size <= 0 || err != nil || len(digest) != sha256.Size || !ed25519.Verify(key, m.message(), m.Signature) {
		return errors.New("invalid connector release signature or target")
	}
	return nil
}

// Copy verifies exactly the signed byte count and digest before activation.
func (m Manifest) Copy(dst io.Writer, src io.Reader) error {
	h := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(dst, h), src, m.Size); err != nil {
		return err
	}
	var extra [1]byte
	if n, err := io.ReadFull(src, extra[:]); n != 0 || err != io.EOF || hex.EncodeToString(h.Sum(nil)) != m.Digest {
		return errors.New("connector digest or size mismatch")
	}
	return nil
}
