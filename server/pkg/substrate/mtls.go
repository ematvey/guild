package substrate

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// CredentialLoader dynamically loads a Kubernetes podCertificate projected
// credential bundle (leaf cert, chain, and ECDSA private key in a single PEM
// file) and reloads automatically when kubelet rotates the file on disk.
//
// File stats are cached under a mutex so handshakes do not hammer disk while
// still picking up rotations immediately on the next TLS handshake.
type CredentialLoader struct {
	path string

	mu      sync.RWMutex
	cert    *tls.Certificate
	modTime time.Time
	size    int64
	info    os.FileInfo
}

// NewCredentialLoader creates a loader for credential-bundle.pem and verifies
// the initial PEM bundle can be parsed immediately.
func NewCredentialLoader(path string) (*CredentialLoader, error) {
	if path == "" {
		return nil, errors.New("credential bundle path is required")
	}
	l := &CredentialLoader{path: path}
	if _, err := l.CurrentCertificate(); err != nil {
		return nil, err
	}
	return l, nil
}

// CurrentCertificate returns the latest parsed client certificate, reloading
// from disk whenever the file metadata or underlying inode changes.
func (l *CredentialLoader) CurrentCertificate() (*tls.Certificate, error) {
	st, err := os.Stat(l.path)
	if err != nil {
		return nil, fmt.Errorf("stat credential bundle %q: %w", l.path, err)
	}

	l.mu.RLock()
	if l.cert != nil &&
		l.size == st.Size() &&
		l.modTime.Equal(st.ModTime()) &&
		l.info != nil &&
		os.SameFile(l.info, st) {
		cert := l.cert
		l.mu.RUnlock()
		return cert, nil
	}
	l.mu.RUnlock()

	l.mu.Lock()
	defer l.mu.Unlock()

	// Re-stat under write lock to avoid redundant reloads under concurrency.
	st, err = os.Stat(l.path)
	if err != nil {
		return nil, fmt.Errorf("stat credential bundle %q: %w", l.path, err)
	}
	if l.cert != nil &&
		l.size == st.Size() &&
		l.modTime.Equal(st.ModTime()) &&
		l.info != nil &&
		os.SameFile(l.info, st) {
		return l.cert, nil
	}

	pemBytes, err := os.ReadFile(l.path)
	if err != nil {
		return nil, fmt.Errorf("read credential bundle %q: %w", l.path, err)
	}
	parsed, err := tls.X509KeyPair(pemBytes, pemBytes)
	if err != nil {
		return nil, fmt.Errorf("parse credential bundle %q: %w", l.path, err)
	}
	if len(parsed.Certificate) > 0 {
		if leaf, err := x509.ParseCertificate(parsed.Certificate[0]); err == nil {
			parsed.Leaf = leaf
		}
	}

	l.cert = &parsed
	l.modTime = st.ModTime()
	l.size = st.Size()
	l.info = st
	return l.cert, nil
}

// GetClientCertificate satisfies tls.Config.GetClientCertificate.
func (l *CredentialLoader) GetClientCertificate(_ *tls.CertificateRequestInfo) (*tls.Certificate, error) {
	return l.CurrentCertificate()
}

// CABundleLoader dynamically loads a Kubernetes ClusterTrustBundle CA file
// (servicedns.podcert.ate.dev/identity) and reloads automatically on rotation.
type CABundleLoader struct {
	path string

	mu      sync.RWMutex
	pool    *x509.CertPool
	modTime time.Time
	size    int64
	info    os.FileInfo
}

// NewCABundleLoader creates a CA bundle loader and validates the initial file.
func NewCABundleLoader(path string) (*CABundleLoader, error) {
	if path == "" {
		return nil, errors.New("CA bundle path is required")
	}
	l := &CABundleLoader{path: path}
	if _, err := l.Pool(); err != nil {
		return nil, err
	}
	return l, nil
}

// Pool returns the current CA CertPool, refreshing automatically when the file
// changes on disk.
func (l *CABundleLoader) Pool() (*x509.CertPool, error) {
	st, err := os.Stat(l.path)
	if err != nil {
		return nil, fmt.Errorf("stat CA bundle %q: %w", l.path, err)
	}

	l.mu.RLock()
	if l.pool != nil &&
		l.size == st.Size() &&
		l.modTime.Equal(st.ModTime()) &&
		l.info != nil &&
		os.SameFile(l.info, st) {
		pool := l.pool
		l.mu.RUnlock()
		return pool, nil
	}
	l.mu.RUnlock()

	l.mu.Lock()
	defer l.mu.Unlock()

	st, err = os.Stat(l.path)
	if err != nil {
		return nil, fmt.Errorf("stat CA bundle %q: %w", l.path, err)
	}
	if l.pool != nil &&
		l.size == st.Size() &&
		l.modTime.Equal(st.ModTime()) &&
		l.info != nil &&
		os.SameFile(l.info, st) {
		return l.pool, nil
	}

	pemBytes, err := os.ReadFile(l.path)
	if err != nil {
		return nil, fmt.Errorf("read CA bundle %q: %w", l.path, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("no valid PEM certificates found in CA bundle %q", l.path)
	}

	l.pool = pool
	l.modTime = st.ModTime()
	l.size = st.Size()
	l.info = st
	return l.pool, nil
}

// NewMTLSConfig builds a TLS 1.3 client tls.Config with dynamic SPIFFE client
// certificate reloading and dynamic ClusterTrustBundle CA verification on every
// handshake.
func NewMTLSConfig(serverName string, caLoader *CABundleLoader, credLoader *CredentialLoader) (*tls.Config, error) {
	if serverName == "" {
		return nil, errors.New("serverName is required")
	}
	if caLoader == nil {
		return nil, errors.New("caLoader is required")
	}
	initialPool, err := caLoader.Pool()
	if err != nil {
		return nil, err
	}
	if credLoader != nil {
		if _, err := credLoader.CurrentCertificate(); err != nil {
			return nil, err
		}
	}

	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: serverName,
		RootCAs:    initialPool,
		// Dynamic RootCAs verification: bypass static RootCAs check and perform
		// full x509 chain + ServerName verification against the freshly loaded
		// ClusterTrustBundle on every handshake.
		InsecureSkipVerify: true,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			return verifyPeerChain(rawCerts, serverName, caLoader)
		},
	}
	if credLoader != nil {
		cfg.GetClientCertificate = credLoader.GetClientCertificate
	}
	return cfg, nil
}

// NewServerCATLSConfig builds a TLS 1.3 client tls.Config without a client SVID
// (e.g., for guild-gateway fetching JWKS from https://idp.ate-system.svc).
func NewServerCATLSConfig(serverName string, caLoader *CABundleLoader) (*tls.Config, error) {
	return NewMTLSConfig(serverName, caLoader, nil)
}

func verifyPeerChain(rawCerts [][]byte, serverName string, caLoader *CABundleLoader) error {
	if len(rawCerts) == 0 {
		return errors.New("server presented no TLS certificates")
	}
	certs := make([]*x509.Certificate, len(rawCerts))
	for i, raw := range rawCerts {
		c, err := x509.ParseCertificate(raw)
		if err != nil {
			return fmt.Errorf("parse server certificate[%d]: %w", i, err)
		}
		certs[i] = c
	}
	pool, err := caLoader.Pool()
	if err != nil {
		return fmt.Errorf("load CA bundle: %w", err)
	}
	intermediates := x509.NewCertPool()
	for _, c := range certs[1:] {
		intermediates.AddCert(c)
	}
	opts := x509.VerifyOptions{
		DNSName:       serverName,
		Intermediates: intermediates,
		Roots:         pool,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if _, err := certs[0].Verify(opts); err != nil {
		return fmt.Errorf("verify server certificate for %q: %w", serverName, err)
	}
	return nil
}
