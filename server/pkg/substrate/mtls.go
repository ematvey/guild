package substrate

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"google.golang.org/grpc/credentials"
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

// NewMTLSConfig builds a verified TLS 1.3 client tls.Config using the latest
// ClusterTrustBundle CA pool and dynamic SPIFFE client certificate reloading.
func NewMTLSConfig(serverName string, caLoader *CABundleLoader, credLoader *CredentialLoader) (*tls.Config, error) {
	if serverName == "" {
		return nil, errors.New("serverName is required")
	}
	if caLoader == nil {
		return nil, errors.New("caLoader is required")
	}
	pool, err := caLoader.Pool()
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
		RootCAs:    pool,
	}
	if credLoader != nil {
		cfg.GetClientCertificate = credLoader.GetClientCertificate
	}
	return cfg, nil
}

// NewServerCATLSConfig builds a verified TLS 1.3 client tls.Config without a client SVID
// (e.g., for guild-gateway fetching JWKS from https://idp.ate-system.svc).
func NewServerCATLSConfig(serverName string, caLoader *CABundleLoader) (*tls.Config, error) {
	return NewMTLSConfig(serverName, caLoader, nil)
}

// NewDynamicDialTLSContext returns an http.Transport.DialTLSContext function that
// refreshes the ClusterTrustBundle CA pool and SPIFFE client certificate on every
// new TLS handshake while using standard Go x509 certificate verification.
func NewDynamicDialTLSContext(serverName string, caLoader *CABundleLoader, credLoader *CredentialLoader) (func(ctx context.Context, network, addr string) (net.Conn, error), error) {
	if _, err := NewMTLSConfig(serverName, caLoader, credLoader); err != nil {
		return nil, err
	}
	baseDialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		cfg, err := NewMTLSConfig(serverName, caLoader, credLoader)
		if err != nil {
			return nil, err
		}
		d := &tls.Dialer{
			NetDialer: baseDialer,
			Config:    cfg,
		}
		return d.DialContext(ctx, network, addr)
	}, nil
}

// NewDynamicMTLSCredentials returns gRPC TransportCredentials that refresh the
// ClusterTrustBundle CA pool on every new handshake while using standard Go TLS
// certificate verification.
func NewDynamicMTLSCredentials(serverName string, caLoader *CABundleLoader, credLoader *CredentialLoader) (credentials.TransportCredentials, error) {
	if _, err := NewMTLSConfig(serverName, caLoader, credLoader); err != nil {
		return nil, err
	}
	return &dynamicMTLSCreds{
		serverName: serverName,
		caLoader:   caLoader,
		credLoader: credLoader,
	}, nil
}

type dynamicMTLSCreds struct {
	serverName string
	caLoader   *CABundleLoader
	credLoader *CredentialLoader
}

func (c *dynamicMTLSCreds) ClientHandshake(ctx context.Context, authority string, rawConn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	cfg, err := NewMTLSConfig(c.serverName, c.caLoader, c.credLoader)
	if err != nil {
		return nil, nil, err
	}
	cfg.NextProtos = []string{"h2"}
	return credentials.NewTLS(cfg).ClientHandshake(ctx, authority, rawConn)
}

func (c *dynamicMTLSCreds) ServerHandshake(rawConn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return nil, nil, errors.New("dynamicMTLSCreds is client-only")
}

func (c *dynamicMTLSCreds) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{
		SecurityProtocol: "tls",
		SecurityVersion:  "1.3",
		ServerName:       c.serverName,
	}
}

func (c *dynamicMTLSCreds) Clone() credentials.TransportCredentials {
	return &dynamicMTLSCreds{
		serverName: c.serverName,
		caLoader:   c.caLoader,
		credLoader: c.credLoader,
	}
}

func (c *dynamicMTLSCreds) OverrideServerName(name string) error {
	if name != "" {
		c.serverName = name
	}
	return nil
}
