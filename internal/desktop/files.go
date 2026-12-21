package desktop

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	certFile  = "tls-cert.pem"
	keyFile   = "tls-key.pem"
	tokenFile = "token"
	logFile   = "controller.log"

	certLifetime = 365 * 24 * time.Hour
	// certRenewal renews ahead of expiry, so a controller started just before
	// it never serves an expired cert.
	certRenewal = 7 * 24 * time.Hour
)

// files are what one controller start needs: the TLS pair it serves, the
// pool a client pins it with and the bearer token it accepts.
type files struct {
	cert  string
	key   string
	token string
	pool  *x509.CertPool
	value string
}

// prepare makes dir private, keeps a still-valid cert or writes a new one,
// and writes a fresh token: each start gets its own.
func prepare(dir string) (*files, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	f := &files{cert: filepath.Join(dir, certFile), key: filepath.Join(dir, keyFile), token: filepath.Join(dir, tokenFile)}
	pool, err := loadCert(f.cert, f.key)
	if err != nil {
		if pool, err = writeCert(f.cert, f.key); err != nil {
			return nil, fmt.Errorf("tls cert: %w", err)
		}
	}
	f.pool = pool
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	f.value = hex.EncodeToString(raw)
	if err := writePrivate(f.token, []byte(f.value+"\n")); err != nil {
		return nil, err
	}
	return f, nil
}

// loadCert accepts the existing pair only when it still matches, covers
// 127.0.0.1 and has more than certRenewal left.
func loadCert(certPath, keyPath string) (*x509.CertPool, error) {
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	leaf := pair.Leaf
	if leaf == nil {
		if leaf, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
			return nil, err
		}
	}
	if time.Until(leaf.NotAfter) < certRenewal {
		return nil, errors.New("certificate expires soon")
	}
	if err := leaf.VerifyHostname("127.0.0.1"); err != nil {
		return nil, err
	}
	for _, p := range []string{certPath, keyPath} {
		if err := os.Chmod(p, 0o600); err != nil {
			return nil, err
		}
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return pool, nil
}

func writeCert(certPath, keyPath string) (*x509.CertPool, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "localhost"},
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(certLifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		// Clients trust this cert as their CA, like openssl req -x509 makes it.
		IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := writePrivate(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})); err != nil {
		return nil, err
	}
	if err := writePrivate(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})); err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return pool, nil
}

// writePrivate writes 0600 even over a file that had looser permissions.
func writePrivate(p string, b []byte) error {
	if err := os.WriteFile(p, b, 0o600); err != nil {
		return err
	}
	return os.Chmod(p, 0o600)
}

// pickPort prefers the fixed port so the controller is easy to find in a
// log, and takes any free loopback port when something else holds it.
func pickPort(preferred int) (int, error) {
	if preferred > 0 {
		if l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(preferred))); err == nil {
			l.Close()
			return preferred, nil
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}
